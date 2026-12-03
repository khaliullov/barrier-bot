package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestRunPollBackoffRecoveryAndOffset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	var seenOffsets []int
	var mu sync.Mutex

	b := &Bot{
		pollMinDelay: 5 * time.Millisecond,
		pollMaxDelay: 20 * time.Millisecond,
		fetchUpdates: func(cfg tgbotapi.UpdateConfig) ([]tgbotapi.Update, error) {
			mu.Lock()
			seenOffsets = append(seenOffsets, cfg.Offset)
			mu.Unlock()

			n := calls.Add(1)
			switch n {
			case 1, 2:
				return nil, errors.New("temporary network failure")
			case 3:
				return []tgbotapi.Update{{UpdateID: 100}}, nil
			case 4:
				cancel()
				return nil, context.Canceled
			default:
				return nil, context.Canceled
			}
		},
	}

	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Bot.Run did not stop cleanly")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenOffsets) < 4 {
		t.Fatalf("expected at least 4 poll calls, got %d (%v)", len(seenOffsets), seenOffsets)
	}
	if seenOffsets[3] != 101 {
		t.Fatalf("expected offset to advance to 101 after UpdateID 100, got %d (all: %v)", seenOffsets[3], seenOffsets)
	}
}
