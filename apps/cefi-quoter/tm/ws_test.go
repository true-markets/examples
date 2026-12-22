package tm

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// lateChannel runs a feed that is up on HEARTBEAT, then adds EBBO. The exchange answers each EBBO
// request in turn as answers says ("refuse" or "ignore"), and confirms it after that. It returns
// the feed's states (true is up), waiting up to wait for want.
func lateChannel(t *testing.T, answers []string, want []bool, wait time.Duration) []bool {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		subs := []Subscription{}
		for {
			var m struct {
				Channels []string `json:"channels"`
			}
			if c.ReadJSON(&m) != nil || len(m.Channels) != 1 {
				return
			}
			status := "AUTHENTICATED"
			if m.Channels[0] == "EBBO" && len(answers) > 0 {
				answer := answers[0]
				answers = answers[1:]
				if answer == "ignore" {
					continue
				}
				status = "ERROR"
			} else {
				subs = append(subs, Subscription{Channel: m.Channels[0]})
			}
			if c.WriteJSON(map[string]any{"channel": "WEBSOCKET", "status": status, "subscriptions": subs}) != nil {
				return
			}
		}
	}))
	defer srv.Close()

	key, _ := testKey(t)
	states := make(chan bool, 16)
	f := &Feed{
		Name: "market", URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Key: key,
		Subscriptions: []Subscription{{Channel: "HEARTBEAT"}},
		OnState:       func(up bool, _ string) { states <- up },
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.Run(ctx)

	var got []bool
	deadline := time.After(wait)
	for {
		select {
		case up := <-states:
			got = append(got, up)
			if len(got) == 1 {
				f.Add("EBBO", "BTC-USDC")
			}
			if slices.Equal(got, want) {
				return got
			}
		case <-deadline:
			return got
		}
	}
}

// A channel added to a live feed and refused once takes the feed down; once the retry is
// confirmed the feed is up again, without waiting for a reconnect.
func TestFeedRecoversFromARefusedChannel(t *testing.T) {
	t.Parallel()
	want := []bool{true, false, true}
	if got := lateChannel(t, []string{"refuse"}, want, 6*time.Second); !slices.Equal(got, want) {
		t.Fatalf("states %v, want %v", got, want)
	}
}

// The same when the first retry gets no answer at all: it's asked for again.
func TestFeedRetriesAnUnansweredChannel(t *testing.T) {
	t.Parallel()
	want := []bool{true, false, true}
	if got := lateChannel(t, []string{"refuse", "ignore"}, want, 15*time.Second); !slices.Equal(got, want) {
		t.Fatalf("states %v, want %v", got, want)
	}
}
