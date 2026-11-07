package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Codex OAuth credentials reach upstream over HTTP, so no upstream websocket
// session records terminal IDs. A delayed interrupt for a finished response must
// still be a no-op: an error frame fails the client's next turn, and a local
// claim would cancel that turn.
func TestResponsesLateInterruptOverHTTPUpstreamIsNoOp(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := fmt.Sprintf("r%d", requests.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		if _, errWrite := fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":%q}}\n\n", id); errWrite != nil {
			t.Errorf("write created: %v", errWrite)
			return
		}
		w.(http.Flusher).Flush()
		if id == "r2" {
			<-r.Context().Done()
			return
		}
		if _, errWrite := fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"output\":[]}}\n\n", id); errWrite != nil {
			t.Errorf("write completed: %v", errWrite)
			return
		}
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()

	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	const authID = "late-interrupt-http"
	const model = "late-interrupt-http-model"
	_, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID: authID, Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "synthetic-key", "base_url": upstream.URL},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	defer registry.GetGlobalRegistry().UnregisterClient(authID)

	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	defer downstream.Close()

	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := client.Close(); errClose != nil {
			t.Errorf("close client: %v", errClose)
		}
	}()
	if errDeadline := client.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	send := func(payload string) {
		t.Helper()
		if errWrite := client.WriteMessage(websocket.TextMessage, []byte(payload)); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	expect := func(event, id string) {
		t.Helper()
		_, payload, errRead := client.ReadMessage()
		if errRead != nil {
			t.Fatal(errRead)
		}
		if ojson.GetBytesNoCopy(payload, "type").String() != event || ojson.GetBytesNoCopy(payload, "response.id").String() != id {
			t.Fatalf("expected %s for %s, got %s", event, id, payload)
		}
	}
	create := func(input string) string {
		return fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"role":"user","content":%q}]}`, model, input)
	}

	send(create("first"))
	expect("response.created", "r1")
	expect("response.completed", "r1")

	// The client sends both frames without waiting, as Codex does when a message
	// is queued just as a turn ends. An error here would land on r2.
	send(`{"type":"response.interrupt","response_id":"r1","mode":"discard_partial_items"}`)
	send(create("second"))
	expect("response.created", "r2")

	// The r1 frame must not claim the local path; the r2 frame proves it did not.
	send(`{"type":"response.interrupt","response_id":"r1"}`)
	send(`{"type":"response.interrupt","response_id":"r2"}`)
	expect("response.incomplete", "r2")

	send(`{"type":"response.interrupt","response_id":"r2"}`)
	send(`{"type":"response.interrupt","response_id":"never-seen"}`)
	expect("error", "")
	send(create("third"))
	expect("response.created", "r3")
	expect("response.completed", "r3")
}
