package webrtc

import (
	"testing"

	"github.com/pion/webrtc/v4"
)

func newTestPeer(t *testing.T, userID int64) *Peer {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	return &Peer{UserID: userID, PC: pc}
}

// A replaced PeerConnection's callbacks must not remove the user's new peer.
func TestRemovePeerKeepsNewerPeer(t *testing.T) {
	s := &SFU{peers: map[int64]*Peer{}}
	old, cur := newTestPeer(t, 1), newTestPeer(t, 1)
	s.peers[1] = cur

	s.removePeer(1, old)
	if s.peers[1] != cur {
		t.Fatal("stale peer removed the current one")
	}
	if cur.PC.ConnectionState() == webrtc.PeerConnectionStateClosed {
		t.Fatal("current PeerConnection closed")
	}

	s.removePeer(1, cur)
	if _, ok := s.peers[1]; ok {
		t.Fatal("current peer not removed")
	}
}
