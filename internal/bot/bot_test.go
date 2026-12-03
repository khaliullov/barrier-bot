package bot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/khaliullov/barrier-bot/internal/config"
	"github.com/khaliullov/barrier-bot/internal/storage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNotifyMasterAdminBarrierError(t *testing.T) {
	var mu sync.Mutex
	var sentMessages []struct {
		ChatID string
		Text   string
	}

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm failed: %v", err)
			}
			if strings.HasSuffix(r.URL.Path, "/sendMessage") {
				mu.Lock()
				sentMessages = append(sentMessages, struct {
					ChatID string
					Text   string
				}{
					ChatID: r.FormValue("chat_id"),
					Text:   r.FormValue("text"),
				})
				mu.Unlock()
			}
			body, _ := json.Marshal(map[string]any{
				"ok": true,
				"result": map[string]any{
					"message_id": 1,
					"chat":       map[string]any{"id": 99999, "type": "private"},
				},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}

	api, err := tgbotapi.NewBotAPIWithClient("TEST_TOKEN", "https://api.telegram.test/bot%s/%s", client)
	if err != nil {
		t.Fatalf("NewBotAPIWithClient failed: %v", err)
	}

	tmpFile, err := os.CreateTemp("", "bot_notify_*.toml")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	mgr, err := config.NewManager(tmpFile.Name())
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Update(func(c *config.Config) {
		c.MasterAdminID = 99999
		c.Barriers = []config.Barrier{{Phone: "79991234567", Name: "Северные ворота"}}
		c.Users = []config.User{{TelegramID: 42, FullName: "Иван Петров"}}
	}); err != nil {
		t.Fatal(err)
	}

	b := &Bot{
		api:   api,
		store: storage.NewStore(mgr),
	}

	b.notifyMasterAdminBarrierError("79991234567", 42, "", fmt.Errorf("call failed: 403 Forbidden"))

	mu.Lock()
	defer mu.Unlock()
	if len(sentMessages) != 1 {
		t.Fatalf("expected 1 telegram message, got %d", len(sentMessages))
	}
	msg := sentMessages[0]
	if msg.ChatID != "99999" {
		t.Fatalf("expected chat_id 99999, got %q", msg.ChatID)
	}
	for _, want := range []string{"Северные ворота", "79991234567", "Иван Петров", "42", "403 Forbidden"} {
		if !strings.Contains(msg.Text, want) {
			t.Errorf("expected notification text to contain %q, got:\n%s", want, msg.Text)
		}
	}
}
