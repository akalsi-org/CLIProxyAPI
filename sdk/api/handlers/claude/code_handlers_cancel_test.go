package claude

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type cancelBeforeTokenExecutor struct {
	*preFTKeepAliveClaudeExecutor
	started chan struct{}
}

func (e *cancelBeforeTokenExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	close(e.started)
	return e.preFTKeepAliveClaudeExecutor.ExecuteStream(ctx, auth, req, opts)
}

func TestClaudeMessagesHandlerClientCancelBeforeFirstTokenSets499(t *testing.T) {
	gin.SetMode(gin.TestMode)

	chunks := make(chan coreexecutor.StreamChunk)
	executor := &cancelBeforeTokenExecutor{preFTKeepAliveClaudeExecutor: &preFTKeepAliveClaudeExecutor{chunks: chunks}, started: make(chan struct{})}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	model := "cancel-before-ft-claude-model"
	auth := &coreauth.Auth{ID: "cancel-before-ft-claude-auth", Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		close(chunks)
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewClaudeCodeAPIHandler(base)
	router := gin.New()
	router.POST("/v1/messages", h.ClaudeMessages)

	reqCtx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{\"model\":\""+model+"\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}")).WithContext(reqCtx)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()

	defer cancel()
	go func() {
		select {
		case <-executor.started:
			cancel()
		case <-reqCtx.Done():
		}
	}()

	router.ServeHTTP(recorder, request)

	if recorder.Code != 499 {
		t.Fatalf("status = %d, want 499 on client cancel before first token", recorder.Code)
	}
}
