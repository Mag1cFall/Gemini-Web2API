package adapter

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func newClientWithModels(t *testing.T, accountID string, models []gemini.Model) *gemini.Client {
	t.Helper()
	client, err := gemini.NewClient(gemini.AccountSource{ID: accountID, DisableTelemetry: true}, "", false)
	if err != nil {
		t.Fatalf("NewClient(%s): %v", accountID, err)
	}
	bootstrap := &gemini.Bootstrap{Language: "en"}
	catalogField := reflect.ValueOf(&bootstrap.Catalog).Elem()

	modelsField := catalogField.FieldByName("models")
	reflect.NewAt(modelsField.Type(), unsafe.Pointer(modelsField.UnsafeAddr())).Elem().Set(reflect.ValueOf(models))

	lookup := make(map[string]int, len(models))
	for i, model := range models {
		lookup[gemini.NormalizeModelID(model.ID)] = i
	}
	lookupField := catalogField.FieldByName("lookup")
	reflect.NewAt(lookupField.Type(), unsafe.Pointer(lookupField.UnsafeAddr())).Elem().Set(reflect.ValueOf(lookup))

	bootstrapPtr := reflect.ValueOf(client).Elem().FieldByName("bootstrap")
	reflect.NewAt(bootstrapPtr.Type(), unsafe.Pointer(bootstrapPtr.UnsafeAddr())).Elem().Set(reflect.ValueOf(bootstrap))
	return client
}

func TestLocalModelError(t *testing.T) {
	SetLocalMCPReason(func() (int, string) {
		return http.StatusServiceUnavailable, "当前请求的可用账号范围内没有已登记本机工具的账号"
	})
	defer SetLocalMCPReason(nil)

	baseHydrogen := gemini.Model{ID: "gemini-4-hydrogen", DisplayName: "4 Hydrogen"}
	baseNeon := gemini.Model{ID: "gemini-4-neon", DisplayName: "4 Neon"}
	baseTask := gemini.Model{ID: "gemini-4-hydrogen-task", DisplayName: "4 Hydrogen Task", Feature: gemini.FeatureTask}
	baseTemp := gemini.Model{ID: "gemini-3.5-flash-lite", DisplayName: "3.5 Flash-Lite", TemporaryChat: true}

	t.Run("API key scope excludes account with base model", func(t *testing.T) {
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newClientWithModels(t, "acc-a", []gemini.Model{baseNeon}), "acc-a")
		pool.Add(newClientWithModels(t, "acc-b", []gemini.Model{baseHydrogen}), "acc-b")
		pool.SetAPIKeyAccounts(map[string][]string{"key-a": {"acc-a"}})

		ctx := balancer.ContextWithAPIKey(context.Background(), "key-a")
		if err := localModelError(ctx, pool, "gemini-4-hydrogen-local"); err != nil {
			t.Fatalf("localModelError = %v, want nil when base model is outside API key scope", err)
		}
		err := modelKnown(ctx, pool, "gemini-4-hydrogen-local")
		var protoErr *gemini.ProtocolError
		if !errors.As(err, &protoErr) || protoErr.HTTPStatus != http.StatusNotFound {
			t.Fatalf("modelKnown = %v, want 404 Not Found", err)
		}
	})

	t.Run("MODEL_ACCOUNTS excludes in-scope account with base model", func(t *testing.T) {
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newClientWithModels(t, "acc-a", []gemini.Model{baseHydrogen}), "acc-a")
		pool.Add(newClientWithModels(t, "acc-b", []gemini.Model{baseHydrogen}), "acc-b")
		pool.SetAPIKeyAccounts(map[string][]string{"key-a": {"acc-a"}})
		pool.SetModelAccounts(map[string][]string{"gemini-4-hydrogen": {"acc-b"}})

		ctx := balancer.ContextWithAPIKey(context.Background(), "key-a")
		if err := localModelError(ctx, pool, "gemini-4-hydrogen-local"); err != nil {
			t.Fatalf("localModelError = %v, want nil when MODEL_ACCOUNTS excludes base model from API key scope", err)
		}
	})

	t.Run("in-scope chat model is not derivable and returns 404 explaining Task only", func(t *testing.T) {
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newClientWithModels(t, "acc-a", []gemini.Model{baseHydrogen, baseTask}), "acc-a")
		pool.SetAPIKeyAccounts(map[string][]string{"key-a": {"acc-a"}})

		ctx := balancer.ContextWithAPIKey(context.Background(), "key-a")
		if err := localModelError(ctx, pool, "gemini-4-hydrogen-local"); err != nil {
			t.Fatalf("localModelError = %v, want nil for non-Task chat model", err)
		}
		err := modelKnown(ctx, pool, "gemini-4-hydrogen-local")
		var protoErr *gemini.ProtocolError
		if !errors.As(err, &protoErr) || protoErr.HTTPStatus != http.StatusNotFound || !strings.Contains(protoErr.Message, "本机工具只支持 Task 模型") || !strings.Contains(protoErr.Message, "gemini-4-hydrogen-task-local") {
			t.Fatalf("modelKnown = %v, want 404 explaining Task only and listing gemini-4-hydrogen-task-local", err)
		}
	})

	t.Run("in-scope derivable task model returns local MCP reason", func(t *testing.T) {
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newClientWithModels(t, "acc-a", []gemini.Model{baseTask}), "acc-a")
		pool.SetAPIKeyAccounts(map[string][]string{"key-a": {"acc-a"}})

		ctx := balancer.ContextWithAPIKey(context.Background(), "key-a")
		err := localModelError(ctx, pool, "gemini-4-hydrogen-task-local")
		var protoErr *gemini.ProtocolError
		if !errors.As(err, &protoErr) || protoErr.HTTPStatus != http.StatusServiceUnavailable {
			t.Fatalf("localModelError = %v, want 503", err)
		}
	})

	t.Run("in-scope temporary chat model is not derivable", func(t *testing.T) {
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newClientWithModels(t, "acc-a", []gemini.Model{baseTemp}), "acc-a")
		pool.SetAPIKeyAccounts(map[string][]string{"key-a": {"acc-a"}})

		ctx := balancer.ContextWithAPIKey(context.Background(), "key-a")
		if err := localModelError(ctx, pool, "gemini-3.5-flash-lite-local"); err != nil {
			t.Fatalf("localModelError = %v, want nil for TemporaryChat base model", err)
		}
	})
}
