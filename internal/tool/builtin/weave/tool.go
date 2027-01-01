// Package weave runs one Python script with asynchronous ElBot tool proxies.
package weave

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"elbot/internal/operationresult"
	"elbot/internal/processenv"
	"elbot/internal/tool/share"
	"elbot/internal/workspace"
)

//go:embed runner.py
var runner string

type args struct {
	Code     string
	Mode     string
	Packages []string
	timeout  time.Duration
}

type pipes struct {
	requests     io.Reader // Python 提交的工具调用。
	responses    io.Writer // Go 发送的初始化消息和结果。
	connect      func(context.Context) error
	releaseChild func() // 启动后关闭父进程中多余的子端副本。
	close        func()
}

func Definition(env processenv.Environment) share.ToolDefinition {
	return share.NewBuilder("tool_weave").Async(share.SyncByDefault).
		Description(`执行py代码，也可直接编排已有工具，支持批量、并发和结果处理。默认已import asyncio.gather/pathlib.Path/json/re,可直接使用。复杂、多次工具调用尽量使用该工具，简单别用。code/path二选一。例：
projects = {"Go": "go.dev", "Python": "blog.python.org"}
news = await gather(*(web_search(query=f"{name} release", include_domains=[site], time_range="week", max_results=3) for name, site in projects.items()))#函数名即为已发现工具，不用声明直接使用
report = "\n\n".join(f"## {name}\n{text}" for name, text in zip(projects, news))
Path("weekly.md").write_text(report, encoding="utf-8")
print(await send_file(path="weekly.md"))`).
		Risk(share.RiskHigh).
		SuperadminOnly().
		ForegroundOnly().
		DependsOn("draft").
		Tags("files").
		String("code", "Python 源码。").
		String("path", "直接运行本地脚本，填路径，内容语法和code一致。").
		String("mode", "省略：项目 uv，否则系统 Python。显式 uv：无项目用临时环境，准备失败回退系统 Python。", share.Enum("system", "uv")).
		StringArray("packages", "临时依赖，仅 uv。项目外用 mode=\"uv\"。").
		Number("timeout_s", "总超时，秒，支持小数；默认10。").
		Build(func(ctx context.Context, req share.CallRequest, info share.Info) (operationresult.Result[*share.PreparedCall], error) {
			var input struct {
				args
				Code, Path     *string
				TimeoutSeconds float64 `json:"timeout_s"`
			}
			if err := json.Unmarshal(req.Arguments, &input); err != nil {
				return operationresult.Result[*share.PreparedCall]{Status: operationresult.InvalidArguments, Message: err.Error()}, nil
			}
			a := input.args
			if (input.Code == nil) == (input.Path == nil) || (a.Mode != "" && a.Mode != "system" && a.Mode != "uv") {
				return operationresult.Result[*share.PreparedCall]{Status: operationresult.InvalidArguments, Message: "参数错误"}, nil
			}
			var err error
			a.timeout, err = share.TimeoutDuration(input.TimeoutSeconds, 10*time.Second)
			if err != nil {
				return operationresult.Result[*share.PreparedCall]{Status: operationresult.InvalidArguments, Message: err.Error()}, nil
			}
			var dir string
			if input.Path != nil {
				selected, err := workspace.ResolveWorkspacePath(ctx, *input.Path, workspace.PathResolveOptions{RequireRegularFile: true})
				if err != nil {
					return operationresult.Result[*share.PreparedCall]{}, err
				}
				if selected.Status != operationresult.Success {
					return operationresult.Result[*share.PreparedCall]{Status: selected.Status, Message: selected.Message}, nil
				}
				data, err := os.ReadFile(selected.Data.Path)
				if err != nil {
					return operationresult.Result[*share.PreparedCall]{}, err
				}
				a.Code, dir = string(data), selected.Data.BaseDir
			} else {
				a.Code = *input.Code
				dir, err = workspace.CurrentWorkspaceDir(ctx)
				if err != nil {
					return operationresult.Result[*share.PreparedCall]{}, err
				}
			}
			if strings.TrimSpace(a.Code) == "" {
				return operationresult.Result[*share.PreparedCall]{Status: operationresult.InvalidArguments, Message: "参数错误"}, nil
			}
			details := []share.ConfirmationDetailBlock{
				share.CodeConfirmationDetail("python", a.Code),
				share.FieldsConfirmationDetail(
					share.ConfirmationField{Key: "work_dir", Label: "工作目录", Value: dir},
					share.ConfirmationField{Key: "mode", Label: "Python 模式（空为自动）", Value: a.Mode},
					share.ConfirmationField{Key: "packages", Label: "可能解析或下载的临时依赖", Value: a.Packages},
					share.ConfirmationField{Key: "timeout_s", Label: "超时（秒）", Value: a.timeout.Seconds()},
				),
			}
			return operationresult.Result[*share.PreparedCall]{Status: operationresult.Success, Data: share.NewPreparedCall(req, share.RiskAssessment{Level: info.Risk}, details, func(ctx context.Context) (operationresult.Result[*share.Result], string, error) {
				return run(ctx, env, dir, a)
			})}, nil
		})
}

// uvOptions 返回 uv 启动参数和选择原因；空参数表示使用系统 Python。
func uvOptions(ctx context.Context, env processenv.Environment, dir string, a args) ([]string, string, error) {
	if a.Mode == "system" {
		return nil, `改用 mode="uv"。`, nil
	}
	probe := env.CommandContext(ctx, "uv", "workspace", "dir")
	probe.Dir = dir
	err := probe.Run()
	options := []string{"run", "--quiet"}
	var note string
	var exit *exec.ExitError
	switch {
	case err == nil:
		options = append(options, "--no-sync")
	case errors.As(err, &exit):
		if a.Mode != "uv" {
			return nil, `未检测到 uv 项目，改用 mode="uv"。`, nil
		}
		options = append(options, "--no-project", "--isolated")
		note = "已使用临时 uv 环境。"
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return nil, "未找到 uv", nil
	default:
		return nil, "", err
	}
	for _, pkg := range a.Packages {
		options = append(options, "--with="+pkg)
	}
	return append(options, "--", "python"), note, nil
}

func run(parent context.Context, env processenv.Environment, dir string, a args) (operationresult.Result[*share.Result], string, error) {
	ctx, cancel := context.WithTimeout(parent, a.timeout)
	defer cancel()
	options, note, err := uvOptions(ctx, env, dir, a)
	var warnings []string
	var stdout, stderr share.ProcessOutput
	var dispatched bool // 开始向就绪的 runner 交付代码后，不可再次执行。
	execute := func(name string, prefix []string) error {
		cmd := env.CommandContext(ctx, name, append(prefix, "-X", "utf8", "-u", "-c", runner)...)
		cmd.Dir = dir
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		cmd.WaitDelay = time.Second
		return runProcess(ctx, cmd, a.Code, share.WeaveFromContext(ctx), &dispatched)
	}
	var fallback bool
	if options != nil && ctx.Err() == nil {
		err = execute("uv", options)
		var exit *exec.ExitError
		fallback = !dispatched && ctx.Err() == nil && (errors.As(err, &exit) || errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist))
		if fallback {
			reason := strings.TrimSpace(stderr.String())
			if reason == "" {
				reason = err.Error()
			}
			note = "uv 环境准备失败：" + reason
			stdout, stderr = share.ProcessOutput{}, share.ProcessOutput{}
		} else if dispatched && note != "" {
			warnings = append(warnings, note)
		}
	}
	if (fallback || (options == nil && err == nil)) && ctx.Err() == nil {
		if len(a.Packages) > 0 {
			message := "packages 仅限 uv。" + note
			return operationresult.Result[*share.Result]{Status: operationresult.InvalidArguments, Message: message}, "Python 依赖需要 uv", nil
		}
		if fallback || a.Mode == "uv" {
			warnings = append(warnings, note+"，回退到系统 Python。")
		}
		python := "python3"
		if runtime.GOOS == "windows" {
			python = "python"
		}
		err = execute(python, nil)
	}
	content := stdout.String()
	if text := stderr.String(); text != "" {
		content += "\nstderr:\n" + text
	}
	if ctxErr := ctx.Err(); err != nil || ctxErr != nil {
		status := operationresult.Failed
		if ctxErr != nil {
			err = ctxErr
			status = operationresult.Canceled
			if errors.Is(err, context.DeadlineExceeded) {
				status = operationresult.Timeout
			}
		}
		message := share.AppendWarnings(strings.TrimSpace(fmt.Sprintf("tool_weave: %v\n%s", err, content)), warnings)
		var exit *exec.ExitError
		if status == operationresult.Failed && !errors.As(err, &exit) {
			return operationresult.Result[*share.Result]{}, message, errors.New(message)
		}
		return operationresult.Result[*share.Result]{Status: status, Message: message}, "Python 执行失败", nil
	}
	return operationresult.Result[*share.Result]{Status: operationresult.Success, Data: &share.Result{Content: content, Warnings: warnings}}, "Python 执行完成", nil
}

func runProcess(ctx context.Context, cmd *exec.Cmd, code string, w share.WeaveContext, dispatched *bool) error {
	p, err := openPipes(cmd)
	if err != nil {
		return err
	}
	defer p.close()
	err = cmd.Start()
	p.releaseChild()
	if err != nil {
		return err
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(serviceCtx, p, code, w, dispatched) }()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err = <-exited:
		cancel()
		p.close()
		pipeErr := <-done
		if err == nil && !errors.Is(pipeErr, context.Canceled) && !errors.Is(pipeErr, io.ErrClosedPipe) && !errors.Is(pipeErr, os.ErrClosed) {
			err = pipeErr
		}
	case pipeErr := <-done:
		if pipeErr != nil {
			_ = cmd.Cancel()
		}
		err = <-exited
		if err == nil {
			err = pipeErr
		}
	}
	return err
}

func serve(ctx context.Context, p *pipes, code string, w share.WeaveContext, dispatched *bool) error {
	if err := p.connect(ctx); err != nil {
		return err
	}
	// runner 就绪后才交付用户代码，uv 准备失败可以安全回退。
	var ready [1]byte
	if _, err := io.ReadFull(p.requests, ready[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	enc := json.NewEncoder(p.responses)
	if w.Names == nil {
		w.Names = []string{}
	}
	*dispatched = true
	if err := enc.Encode(map[string]any{"code": code, "names": w.Names}); err != nil {
		return err
	}
	var workers sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)
	defer workers.Wait()
	defer cancel()
	var write sync.Mutex
	dec := json.NewDecoder(p.requests)
	for {
		var req struct {
			ID   uint64
			Name string
			Args json.RawMessage
		}
		err := dec.Decode(&req)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		workers.Go(func() {
			result, err := w.Call(ctx, req.Name, req.Args)
			ok := err == nil && result.Status == operationresult.Success
			text := result.Data
			if err != nil {
				text = err.Error()
			} else if !ok {
				text = result.Message
			}
			write.Lock()
			defer write.Unlock()
			if err := enc.Encode(map[string]any{"id": req.ID, "ok": ok, "text": text}); err != nil {
				cancel()
			}
		})
	}
}
