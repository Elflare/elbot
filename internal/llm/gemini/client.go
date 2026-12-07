package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"elbot/internal/llm"
	"elbot/internal/llm/httpclient"
)

type Client struct {
	baseURL, apiKey string
	provider        map[string]any
	models          map[string]map[string]any
	transport       *httpclient.Client
	retry           llm.RetryOptions
}

func New(baseURL, key string, provider map[string]any, models map[string]map[string]any, options httpclient.Options, retry llm.RetryOptions) (*Client, error) {
	transport, err := httpclient.New(options)
	if err != nil {
		return nil, err
	}
	return &Client{strings.TrimRight(baseURL, "/"), key, provider, models, transport, retry}, nil
}

func (c *Client) RetryOptions() llm.RetryOptions { return c.retry }
func (c *Client) SetRetryNotifier(notify func(context.Context, llm.RetryEvent)) {
	c.retry.OnRetry = notify
}

func (c *Client) Prepare(model string, body map[string]any) ([]byte, error) {
	merged, err := c.requestBody(model, body, nil)
	if err != nil {
		return nil, err
	}
	return json.Marshal(merged)
}

func (c *Client) requestBody(model string, body, extra map[string]any) (map[string]any, error) {
	return llm.AddExtraFields(body, []string{"contents", "systemInstruction", "tools", "toolConfig"}, c.provider, c.models[model], extra)
}

func (c *Client) endpoint(model, action string) string {
	return c.baseURL + "/models/" + url.PathEscape(strings.TrimPrefix(model, "models/")) + ":" + action
}

func (c *Client) do(ctx context.Context, method, endpoint string, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", c.apiKey)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.transport.Do(req, func(resp *http.Response) error {
		var frame Response
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&frame); err != nil || frame.Error == nil {
			return llm.MapProviderError(resp.StatusCode, "", "", "", fmt.Errorf("Gemini: %s", resp.Status))
		}
		return frame.Error.callError(resp.StatusCode)
	})
}

func (c *Client) Stream(ctx context.Context, model string, payload []byte, receive func(Response) error) error {
	resp, err := c.do(ctx, http.MethodPost, c.endpoint(model, "streamGenerateContent")+"?alt=sse", payload)
	if err != nil {
		return err
	}
	stream, err := c.transport.OpenSSE(ctx, resp)
	if err != nil {
		return err
	}
	defer stream.Close()
	finished := false
	for frame := range stream.Frames {
		if frame.Err == io.EOF {
			break
		}
		if frame.Err != nil {
			return llm.MapStreamError(frame.Err)
		}
		var chunk Response
		if err := json.Unmarshal(frame.Data, &chunk); err != nil {
			return llm.MapStreamError(fmt.Errorf("decode Gemini stream: %w", err))
		}
		if err := chunk.check(); err != nil {
			return err
		}
		finished = finished || chunk.FinishReason() != ""
		if err := receive(chunk); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !finished {
		return llm.MapStreamError(fmt.Errorf("Gemini stream closed before finishReason: %w", io.ErrUnexpectedEOF))
	}
	return nil
}

func (c *Client) GenerateText(ctx context.Context, req llm.TextRequest) (llm.TextResult, error) {
	body := map[string]any{"contents": []Content{{Role: "user", Parts: []json.RawMessage{TextPart(req.Input)}}}}
	if req.Instructions != "" {
		body["systemInstruction"] = Content{Parts: []json.RawMessage{TextPart(req.Instructions)}}
	}
	body, err := c.requestBody(req.Model, body, req.ExtraBody)
	if err != nil {
		return llm.TextResult{}, err
	}
	if req.MaxOutputTokens > 0 {
		generation := map[string]any{"maxOutputTokens": req.MaxOutputTokens}
		if configured, exists := body["generationConfig"]; exists {
			fields, ok := configured.(map[string]any)
			if !ok {
				return llm.TextResult{}, fmt.Errorf("Gemini generationConfig must be an object")
			}
			if _, exists := fields["maxOutputTokens"]; exists {
				return llm.TextResult{}, fmt.Errorf("Gemini maxOutputTokens conflicts with the text request limit")
			}
			maps.Copy(generation, fields)
		}
		body["generationConfig"] = generation
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return llm.TextResult{}, err
	}
	resp, err := c.do(ctx, http.MethodPost, c.endpoint(req.Model, "generateContent"), payload)
	if err != nil {
		return llm.TextResult{}, err
	}
	defer resp.Body.Close()
	var response Response
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return llm.TextResult{}, llm.MapTransportError(err)
	}
	if err := response.check(); err != nil {
		return llm.TextResult{}, err
	}
	if err := response.CheckFinish(); err != nil {
		return llm.TextResult{}, err
	}
	var text strings.Builder
	for _, raw := range response.Parts() {
		var part Part
		if err := json.Unmarshal(raw, &part); err != nil {
			return llm.TextResult{}, llm.MapStreamError(err)
		}
		if !part.Thought {
			text.WriteString(part.Text)
		}
	}
	return llm.TextResult{Text: text.String(), Usage: response.Usage()}, nil
}

func (c *Client) ListModels(ctx context.Context) ([]string, error) {
	models, err := c.ListModelMetadata(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(models))
	for i, model := range models {
		ids[i] = model.ID
	}
	return ids, nil
}

func (c *Client) ListModelMetadata(ctx context.Context) ([]llm.ModelMetadata, error) {
	var models []llm.ModelMetadata
	for token := ""; ; {
		page, err := llm.Retry(ctx, c, c.modelPage, token)
		if err != nil {
			return nil, err
		}
		for _, model := range page.Models {
			if slices.Contains(model.Methods, "generateContent") {
				models = append(models, llm.ModelMetadata{ID: strings.TrimPrefix(model.Name, "models/"), ContextWindow: model.InputTokenLimit})
			}
		}
		token = page.NextPageToken
		if token == "" {
			return models, nil
		}
	}
}

type modelsPage struct {
	Models []struct {
		Name            string
		InputTokenLimit int
		Methods         []string `json:"supportedGenerationMethods"`
	}
	NextPageToken string
}

func (c *Client) modelPage(ctx context.Context, token string) (modelsPage, error) {
	var page modelsPage
	resp, err := c.do(ctx, http.MethodGet, c.baseURL+"/models?pageToken="+url.QueryEscape(token), nil)
	if err != nil {
		return page, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return page, llm.MapTransportError(err)
	}
	return page, nil
}
