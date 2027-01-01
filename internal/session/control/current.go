// 职责：实现当前会话的创建、获取、重置及模式激活与切换。
// 通过注入的绑定协调能力保证会话操作的准入与提交顺序。
package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"elbot/internal/operationresult"
	"elbot/internal/session/share"
	"elbot/internal/storage"
)

func (s *Service) DefaultMode() string { return s.cfg.DefaultMode }

func (s *Service) GetOrCreateCurrent(ctx context.Context, scope share.Scope, firstMessage string) (operationresult.Result[*storage.Session], error) {
	ctx, release, err := s.deps.Bindings.EnterScope(ctx, scope)
	if err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	defer release()
	current, err := s.Current(ctx, scope)
	if err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	if current.Status == operationresult.NoCurrentSession {
		return s.Create(ctx, scope, CreateRequest{Title: defaultTitle(firstMessage)})
	}
	return current, nil
}

func (s *Service) Create(ctx context.Context, scope share.Scope, req CreateRequest) (operationresult.Result[*storage.Session], error) {
	return s.create(ctx, scope, req, true)
}

// createCurrent 接收入口已确定并校验的模式，负责创建及绑定提交。
func (s *Service) CreateUnbound(ctx context.Context, scope share.Scope) (operationresult.Result[*storage.Session], error) {
	return s.create(ctx, scope, CreateRequest{}, false)
}

func (s *Service) create(ctx context.Context, scope share.Scope, req CreateRequest, activate bool) (operationresult.Result[*storage.Session], error) {
	if req.Mode == "" {
		req.Mode = s.cfg.DefaultMode
	}
	if err := validateMode(req.Mode); err != nil {
		return operationresult.Result[*storage.Session]{Status: operationresult.InvalidArguments, Message: err.Error()}, nil
	}
	origin := share.ForegroundIDOrigin(scope)
	id, err := s.deps.AllocateID(ctx, origin)
	if err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	var release func()
	if activate {
		ctx, release, err = s.EnterActivation(ctx, scope, id)
	} else {
		ctx, release, err = s.EnterSessions(ctx, id)
	}
	if err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	defer release()
	if activate && s.currentBusy(scope, "") {
		return operationresult.Result[*storage.Session]{Status: operationresult.Busy, Message: "会话正忙"}, nil
	}
	if strings.TrimSpace(req.Title) == "" {
		req.Title = "New session"
	}
	fields, err := storage.DecodeSessionMetadata(req.Metadata)
	if err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	if err := origin.Save(fields); err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	metadata, err := fields.Encode()
	if err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	row := &storage.Session{ID: id, Owner: scope.Owner, Platform: scope.Platform,
		ChatType: scope.ChatType, ChatID: scope.ChatID, Mode: req.Mode, Status: storage.SessionStatusActive,
		Title: req.Title, Metadata: metadata}
	if err := s.deps.Sessions.CreateSession(ctx, row); err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	if activate {
		s.SetCurrent(ctx, scope, row.ID)
	}
	return operationresult.Result[*storage.Session]{Status: operationresult.Success, Data: row}, nil
}

func (s *Service) Current(ctx context.Context, scope share.Scope) (operationresult.Result[*storage.Session], error) {
	bound, err := s.CurrentBound(ctx, scope)
	if err != nil {
		return operationresult.Result[*storage.Session]{}, err
	}
	if bound.Status != operationresult.Success {
		return operationresult.Result[*storage.Session]{Status: bound.Status, Message: bound.Message}, nil
	}
	return operationresult.Result[*storage.Session]{Status: bound.Status, Message: bound.Message, Data: bound.Data.Session}, nil
}

type CurrentBoundData struct {
	Session *storage.Session
	Binding *share.Binding
}

func (s *Service) CurrentBound(ctx context.Context, scope share.Scope) (operationresult.Result[CurrentBoundData], error) {
	ctx, leaveScope, err := s.deps.Bindings.EnterScope(ctx, scope)
	if err != nil {
		return operationresult.Result[CurrentBoundData]{}, err
	}
	defer leaveScope()
	binding := s.CurrentBinding(scope)
	id := scope.TargetSessionID
	if binding != nil {
		id = binding.SessionID()
	} else if id == "" {
		return operationresult.Result[CurrentBoundData]{Status: operationresult.NoCurrentSession, Message: "当前没有会话"}, nil
	}
	ctx, leaveSession, err := s.EnterSessions(ctx, id)
	if err != nil {
		return operationresult.Result[CurrentBoundData]{}, err
	}
	defer leaveSession()
	row, err := s.deps.Sessions.GetSession(ctx, id)
	if errors.Is(err, storage.ErrNotFound) {
		if scope.TargetSessionID != "" {
			return operationresult.Result[CurrentBoundData]{Status: operationresult.NotFound, Message: "会话不存在"}, nil
		}
		s.SetCurrent(ctx, scope, "")
		return operationresult.Result[CurrentBoundData]{Status: operationresult.NoCurrentSession, Message: "当前没有会话"}, nil
	}
	if err != nil {
		return operationresult.Result[CurrentBoundData]{}, err
	}
	if scope.TargetSessionID != "" {
		if !share.CanAccess(scope, row) {
			return operationresult.Result[CurrentBoundData]{Status: operationresult.Forbidden, Message: "无权访问该会话"}, nil
		}
		if row.Platform != scope.Platform || share.IsBackground(row) {
			return operationresult.Result[CurrentBoundData]{Status: operationresult.Incompatible, Message: "此会话不能直接接受前台输入"}, nil
		}
		if binding == nil {
			s.SetCurrent(ctx, scope, id)
			binding = s.CurrentBinding(scope)
		}
	}
	return operationresult.Result[CurrentBoundData]{Status: operationresult.Success, Data: CurrentBoundData{Session: row, Binding: binding}}, nil
}

// FollowCompaction 只激活压缩链末端。每次仅持有当前一跳的准入，不嵌套不同地址的锁。
func (s *Service) FollowCompaction(ctx context.Context, scope share.Scope, id string) (operationresult.Result[CurrentBoundData], error) {
	for {
		if scope.TargetSessionID != "" {
			scope.TargetSessionID = id
		}
		locked, release, err := s.EnterActivation(ctx, scope, id)
		if err != nil {
			return operationresult.Result[CurrentBoundData]{}, err
		}
		row, err := s.deps.Sessions.GetSession(locked, id)
		if err == nil && row.CompactedTo != "" {
			release()
			id = row.CompactedTo
			continue
		}
		defer release()
		if errors.Is(err, storage.ErrNotFound) {
			return operationresult.Result[CurrentBoundData]{Status: operationresult.Conflict, Message: "压缩后继已删除，请重新发送消息"}, nil
		}
		if err != nil {
			return operationresult.Result[CurrentBoundData]{}, err
		}
		if !share.CanAccess(scope, row) || row.Platform != scope.Platform || share.IsBackground(row) {
			return operationresult.Result[CurrentBoundData]{Status: operationresult.Forbidden, Message: "无法继续此压缩会话"}, nil
		}
		if row.ArchivedAt != nil {
			return operationresult.Result[CurrentBoundData]{Status: operationresult.Rejected, Message: "会话 " + id + " 已归档，取消归档后可继续"}, nil
		}
		if s.currentBusy(scope, id) {
			return operationresult.Result[CurrentBoundData]{Status: operationresult.Busy, Message: "会话正忙"}, nil
		}
		s.SetCurrent(locked, scope, id)
		return operationresult.Result[CurrentBoundData]{Status: operationresult.Success, Data: CurrentBoundData{Session: row, Binding: s.CurrentBinding(scope)}}, nil
	}
}

func (s *Service) ResetCurrent(ctx context.Context, scope share.Scope) (operationresult.Result[struct{}], error) {
	ctx, release, err := s.EnterActivation(ctx, scope)
	if err != nil {
		return operationresult.Result[struct{}]{}, err
	}
	defer release()
	if s.currentBusy(scope, "") {
		return operationresult.Result[struct{}]{Status: operationresult.Busy, Message: "会话正忙"}, nil
	}
	s.SetCurrent(ctx, scope, "")
	return operationresult.Result[struct{}]{Status: operationresult.Success}, nil
}

func (s *Service) ActivateMode(ctx context.Context, scope share.Scope, req ActivateModeRequest) (operationresult.Result[ActivateModeResult], error) {
	if err := validateMode(req.Mode); err != nil {
		return operationresult.Result[ActivateModeResult]{Status: operationresult.InvalidArguments, Message: err.Error()}, nil
	}
	ctx, release, err := s.deps.Bindings.EnterScope(ctx, scope)
	if err != nil {
		return operationresult.Result[ActivateModeResult]{}, err
	}
	defer release()
	locked, leave, err := s.EnterActivation(ctx, scope)
	if err != nil {
		return operationresult.Result[ActivateModeResult]{}, err
	}
	current, err := s.Current(locked, scope)
	if err != nil {
		return operationresult.Result[ActivateModeResult]{}, err
	}
	if current.Status == operationresult.NoCurrentSession {
		leave() // 释放旧 Session 准入，再创建新的目标。
		created, err := s.Create(ctx, scope, CreateRequest{Title: req.NewSessionTitle, Mode: req.Mode})
		if err != nil {
			return operationresult.Result[ActivateModeResult]{}, err
		}
		if created.Status != operationresult.Success {
			return operationresult.Result[ActivateModeResult]{Status: created.Status, Message: created.Message}, nil
		}
		return operationresult.Result[ActivateModeResult]{Status: operationresult.Success, Data: ActivateModeResult{Session: created.Data}}, nil
	}
	defer leave()
	row := current.Data
	if row.Mode == req.Mode {
		return operationresult.Result[ActivateModeResult]{Status: operationresult.Success, Data: ActivateModeResult{Session: row, AlreadyActive: true}}, nil
	}
	if s.sessionBusy(row.ID) {
		return operationresult.Result[ActivateModeResult]{Status: operationresult.Busy, Message: "会话正忙"}, nil
	}
	if req.Mode == storage.SessionModeChat {
		messages, err := s.deps.Messages.ListSessionMessages(locked, row.ID)
		if err != nil {
			return operationresult.Result[ActivateModeResult]{}, err
		}
		if len(messages) != 0 {
			return operationresult.Result[ActivateModeResult]{Status: operationresult.Conflict, Message: "切换到 chat 模式需要空会话"}, nil
		}
	}
	row, err = s.deps.Sessions.MutateSession(locked, row.ID, func(row *storage.Session) error {
		row.Mode, row.UpdatedAt = req.Mode, time.Now()
		return nil
	})
	if err != nil {
		return operationresult.Result[ActivateModeResult]{}, err
	}
	return operationresult.Result[ActivateModeResult]{Status: operationresult.Success, Data: ActivateModeResult{Session: row}}, nil
}

// SetCurrent 的调用者持有 Scope 及源、目标 Session 准入。
// 绑定变化由 Binding 提交；Control 只维护与该激活对应的计时和退役状态。
func (s *Service) SetCurrent(ctx context.Context, scope share.Scope, id string) {
	old := s.CurrentBinding(scope)
	s.deps.Bindings.SetCurrent(ctx, scope, id)
	next := s.CurrentBinding(scope)
	if old == next {
		return
	}
	if old != nil {
		s.forgetBinding(old)
	}
	if next != nil {
		s.trackBinding(next)
	}
	if old != nil {
		s.releaseSessionIfIdle(old.SessionID())
	}
}

func (s *Service) currentBusy(scope share.Scope, target string) bool {
	if current := s.CurrentBinding(scope); current != nil && current.SessionID() != target {
		return s.sessionBusy(current.SessionID())
	}
	return false
}

func validateMode(mode string) error {
	if mode == storage.SessionModeWork || mode == storage.SessionModeChat {
		return nil
	}
	return fmt.Errorf("invalid session mode %q", mode)
}

func defaultTitle(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return "New session"
	}
	if utf8.RuneCountInString(text) <= 40 {
		return text
	}
	return string([]rune(text)[:40]) + "..."
}
