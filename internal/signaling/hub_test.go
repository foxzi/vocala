package signaling

import (
	"io"
	"testing"

	"github.com/foxzi/vocala/internal/channel"
	"github.com/gorilla/websocket"
)

func TestHubReplacementOwnsRegistration(t *testing.T) {
	h := &Hub{clients: make(map[int64]*Client)}
	first := &Client{UserID: 42}
	second := &Client{UserID: 42}

	if replaced := h.Register(first); replaced {
		t.Fatal("first registration unexpectedly replaced a client")
	}
	if replaced := h.Register(second); !replaced {
		t.Fatal("second registration did not report replacement")
	}
	if removed := h.Unregister(first); removed {
		t.Fatal("displaced client removed the active registration")
	}
	if got := h.clients[42]; got != second {
		t.Fatal("displaced client changed the active registration")
	}
	if removed := h.Unregister(second); !removed {
		t.Fatal("active client was not unregistered")
	}
}

// A user whose connection dropped keeps their call until the grace ends,
// unless a newer connection took it over or dropped in turn.
func TestDroppedUserKeepsCallForGrace(t *testing.T) {
	withRecorder(t)
	const ch, user = 601, 61
	channel.Join(ch, user, "dora")
	t.Cleanup(func() { channel.Leave(user) })

	first := &Client{UserID: user}
	holdAfterDrop(first, ch)
	resumeAfterDrop(user) // the new connection rejoined
	leaveAfterDrop(first)
	if channel.GetUserChannel(user) != ch {
		t.Fatal("a stale grace timer removed the reconnected user")
	}

	second := &Client{UserID: user}
	holdAfterDrop(second, ch)
	leaveAfterDrop(first)
	if channel.GetUserChannel(user) != ch {
		t.Fatal("an older drop's timer ended the newer drop's grace")
	}
	leaveAfterDrop(second)
	if channel.GetUserChannel(user) != 0 {
		t.Fatal("the user stayed in the call after the grace")
	}
}

func TestUnexpectedDrop(t *testing.T) {
	cases := []struct {
		name   string
		reason *closeReason
		err    error
		want   bool
	}{
		{"network", nil, io.ErrUnexpectedEOF, true},
		{"abnormal close", nil, &websocket.CloseError{Code: websocket.CloseAbnormalClosure}, true},
		{"page closed", nil, &websocket.CloseError{Code: websocket.CloseGoingAway}, false},
		{"write timeout", &closeReason{text: "write timeout", warn: true}, io.EOF, true},
		{"closed by server", &closeReason{text: "kicked", warn: false}, io.EOF, false},
	}
	for _, tc := range cases {
		c := &Client{}
		if tc.reason != nil {
			c.closeReason.Store(tc.reason)
		}
		if got := c.unexpectedDrop(tc.err); got != tc.want {
			t.Errorf("%s: unexpectedDrop = %v, want %v", tc.name, got, tc.want)
		}
	}
}
