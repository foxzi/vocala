package signaling

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/foxzi/vocala/internal/logger"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/foxzi/vocala/internal/auth"
	"github.com/foxzi/vocala/internal/channel"
	"github.com/foxzi/vocala/internal/database"
	"github.com/foxzi/vocala/internal/recording"
	rtc "github.com/foxzi/vocala/internal/webrtc"
	"github.com/gorilla/websocket"
	"golang.org/x/time/rate"
)

// Maximum WebSocket message size (default 512 KB)
var maxMessageSize int64 = 512 * 1024

// SetMaxMessageSize overrides the default WebSocket message size limit.
func SetMaxMessageSize(size int64) {
	maxMessageSize = size
}

const (
	// sessionReplacedCloseCode tells a browser that another window for the
	// same account took ownership of the session. Application close codes
	// may use the 4000-4999 range.
	sessionReplacedCloseCode = 4001
	// pongWait — how long we wait for a pong from the client before
	// considering the connection dead. Must be > pingPeriod.
	pongWait = 60 * time.Second
	// pingPeriod — how often we send pings. Must be < pongWait.
	pingPeriod = 30 * time.Second
	// writeWait — deadline for a single WriteMessage call.
	writeWait = 10 * time.Second
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true // non-browser clients
		}
		// Allow same-origin requests
		host := r.Host
		return origin == "http://"+host || origin == "https://"+host
	},
}

type Message struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type Client struct {
	UserID         int64
	Username       string
	IsAdmin        bool
	Conn           *websocket.Conn
	Send           chan []byte // text JSON messages
	SendPriority   chan []byte // critical signaling messages (offer/answer/ICE) — must not be dropped
	SendMedia      chan []byte // binary media frames
	wsMedia        atomic.Bool // this client sends audio over WS instead of WebRTC (mobile fallback)
	IsGuest        bool
	GuestChannelID int64                       // if guest, restrict to this channel only
	guestToken     string                      // the guest's session, ended when kicked out of a meeting
	closeReason    atomic.Pointer[closeReason] // why the server closed Conn, logged when readPump exits
	lastDropLog    atomic.Int64                // unix nanos of the last "dropped" log line
	lastClientLog  atomic.Int64                // unix nanos of the last client_log line
}

type closeReason struct {
	text string
	warn bool
}

// dropLogInterval rate-limits the "messages dropped" warnings per client.
const dropLogInterval = 10 * time.Second

// clientLogInterval and clientLogMaxLen bound the client_log lines a client
// can put into the server log.
const (
	clientLogInterval = time.Second
	clientLogMaxLen   = 200
)

// closeWith records why the server drops this connection and closes it.
// Only the first reason is kept: it is the cause, the rest are echoes.
func (c *Client) closeWith(text string, warn bool) {
	c.closeReason.CompareAndSwap(nil, &closeReason{text: text, warn: warn})
	c.Conn.Close()
}

// logDrop logs a dropped message at most once per dropLogInterval.
func (c *Client) logDrop(format string, args ...any) {
	now := time.Now().UnixNano()
	last := c.lastDropLog.Load()
	if now-last < int64(dropLogInterval) || !c.lastDropLog.CompareAndSwap(last, now) {
		return
	}
	logger.Warn(format, args...)
}

// queue puts msg on the Send queue, dropping it if the client is too slow.
func (c *Client) queue(msg []byte) {
	select {
	case c.Send <- msg:
	default:
		c.logDrop("signaling: send queue full for user %d (%s), dropping messages", c.UserID, c.Username)
	}
}

// logDisconnect explains why readPump ended: a reason set by the server,
// a close frame from the browser, or a dead connection.
func (c *Client) logDisconnect(err error) {
	log := logger.Warn
	var why string
	var closeErr *websocket.CloseError
	var netErr net.Error
	switch r := c.closeReason.Load(); {
	case r != nil:
		why = r.text
		if !r.warn {
			log = logger.Info
		}
	case errors.As(err, &closeErr):
		why = fmt.Sprintf("websocket closed: code=%d text=%q", closeErr.Code, closeErr.Text)
		if closeErr.Code == websocket.CloseNormalClosure || closeErr.Code == websocket.CloseGoingAway {
			log = logger.Info
		}
	case errors.As(err, &netErr) && netErr.Timeout():
		why = fmt.Sprintf("no pong within %s", pongWait)
	default:
		why = fmt.Sprintf("read error: %v", err)
	}
	log("signaling: user %d (%s) disconnected: %s", c.UserID, c.Username, why)
}

type Hub struct {
	mu      sync.RWMutex
	clients map[int64]*Client
}

var GlobalHub = &Hub{
	clients: make(map[int64]*Client),
}

// Screen share preview store: channelID -> latest screen_preview JSON message
var (
	previewMu       sync.RWMutex
	channelPreviews = map[int64][]byte{}
)

var (
	watchersMu sync.RWMutex
	watchers   = make(map[int64]map[int64]struct{})
)

func addChatWatcher(channelID, userID int64) {
	watchersMu.Lock()
	defer watchersMu.Unlock()
	if watchers[channelID] == nil {
		watchers[channelID] = make(map[int64]struct{})
	}
	watchers[channelID][userID] = struct{}{}
}

func removeChatWatcher(channelID, userID int64) {
	watchersMu.Lock()
	defer watchersMu.Unlock()
	if set, ok := watchers[channelID]; ok {
		delete(set, userID)
		if len(set) == 0 {
			delete(watchers, channelID)
		}
	}
}

func removeUserFromAllWatchers(userID int64) {
	watchersMu.Lock()
	defer watchersMu.Unlock()
	for chID, set := range watchers {
		delete(set, userID)
		if len(set) == 0 {
			delete(watchers, chID)
		}
	}
}

func chatWatchersOf(channelID int64) []int64 {
	watchersMu.RLock()
	defer watchersMu.RUnlock()
	set := watchers[channelID]
	if len(set) == 0 {
		return nil
	}
	out := make([]int64, 0, len(set))
	for uid := range set {
		out = append(out, uid)
	}
	return out
}

// Per-(from,to) huddle invite throttle: at most one invite every 5 seconds.
const huddleInviteCooldown = 5 * time.Second

var (
	huddleInviteMu   sync.Mutex
	huddleInviteLast = map[[2]int64]time.Time{}
)

func huddleInviteAllowed(from, to int64) bool {
	huddleInviteMu.Lock()
	defer huddleInviteMu.Unlock()
	key := [2]int64{from, to}
	now := time.Now()
	if last, ok := huddleInviteLast[key]; ok && now.Sub(last) < huddleInviteCooldown {
		return false
	}
	huddleInviteLast[key] = now
	// Opportunistic cleanup: drop entries older than 1h.
	if len(huddleInviteLast) > 1024 {
		cutoff := now.Add(-time.Hour)
		for k, t := range huddleInviteLast {
			if t.Before(cutoff) {
				delete(huddleInviteLast, k)
			}
		}
	}
	return true
}

func (h *Hub) Register(client *Client) bool {
	h.mu.Lock()
	old := h.clients[client.UserID]
	h.clients[client.UserID] = client
	h.mu.Unlock()

	if old == nil || old == client {
		return false
	}

	// Tell the displaced browser not to reconnect. Without an explicit close
	// code, two tabs continually reconnect and evict each other.
	if old.Conn != nil {
		_ = old.Conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(sessionReplacedCloseCode, "session opened in another window"),
			time.Now().Add(writeWait),
		)
		old.closeWith(fmt.Sprintf("replaced by a new session (%d)", sessionReplacedCloseCode), false)
	}
	return true
}

func (h *Hub) Unregister(client *Client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Only remove if this is still the current client for this user
	// (a newer connection may have replaced this one via Register)
	if current, ok := h.clients[client.UserID]; ok && current == client {
		delete(h.clients, client.UserID)
		removeUserFromAllWatchers(client.UserID)
		return true
	}
	return false
}

func (h *Hub) Broadcast(msg []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, client := range h.clients {
		client.queue(msg)
	}
}

// BroadcastVisible sends msg to members, and to guests only for their own
// channel, so guests do not see who is in other channels.
func (h *Hub) BroadcastVisible(msg []byte, guestMsg func(guestChannelID int64) []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, client := range h.clients {
		m := msg
		if client.IsGuest {
			if m = guestMsg(client.GuestChannelID); m == nil {
				continue
			}
		}
		client.queue(m)
	}
}

func (h *Hub) BroadcastToChannel(channelID int64, msg []byte) {
	users := channel.GetUsers(channelID)
	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, u := range users {
		if client, ok := h.clients[u.ID]; ok {
			client.queue(msg)
		}
	}
}

// BroadcastToChannelExcept behaves like BroadcastToChannel but skips
// excludeUserID, for events that are only meaningful to other participants
// (e.g. a user's own camera_on echoing back to them triggers a spurious
// client-side renegotiation since they never render a remote tile for
// themselves).
func (h *Hub) BroadcastToChannelExcept(channelID int64, excludeUserID int64, msg []byte) {
	users := channel.GetUsers(channelID)
	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, u := range users {
		if u.ID == excludeUserID {
			continue
		}
		if client, ok := h.clients[u.ID]; ok {
			client.queue(msg)
		}
	}
}

// BroadcastChatToChannel sends a chat-related message (chat_message,
// chat_reaction, chat_reaction_remove, etc.) to both voice presence users
// and chat-only watchers of the channel. For DM channels we strictly
// limit delivery to the two DM participants (privacy invariant).
func (h *Hub) BroadcastChatToChannel(channelID int64, msg []byte) {
	users := channel.GetUsers(channelID)
	w := chatWatchersOf(channelID)
	ch, _ := channel.GetByID(channelID)
	isDM := ch != nil && ch.IsDM
	allowed := map[int64]struct{}{}
	if isDM {
		if ch.DMUserA > 0 {
			allowed[ch.DMUserA] = struct{}{}
		}
		if ch.DMUserB > 0 {
			allowed[ch.DMUserB] = struct{}{}
		}
	}
	seen := make(map[int64]struct{}, len(users)+len(w))
	h.mu.RLock()
	defer h.mu.RUnlock()
	deliver := func(uid int64) {
		if isDM {
			if _, ok := allowed[uid]; !ok {
				return
			}
		}
		if _, ok := seen[uid]; ok {
			return
		}
		seen[uid] = struct{}{}
		if client, ok := h.clients[uid]; ok {
			client.queue(msg)
		}
	}
	for _, u := range users {
		deliver(u.ID)
	}
	for _, uid := range w {
		deliver(uid)
	}
}

func (h *Hub) SendTo(userID int64, msg []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if client, ok := h.clients[userID]; ok {
		client.queue(msg)
	}
}

// SendToPriority delivers a critical signaling message to a user.
// If the priority buffer is full, the client is considered stuck
// and its connection is closed so it can reconnect cleanly,
// rather than silently losing the message.
func (h *Hub) SendToPriority(userID int64, msg []byte) {
	h.mu.RLock()
	client, ok := h.clients[userID]
	h.mu.RUnlock()
	if !ok {
		return
	}
	select {
	case client.SendPriority <- msg:
	default:
		client.closeWith("priority queue full", true)
	}
}

// guestIDFromToken maps a guest session token to a stable negative UserID.
// Same token -> same ID on every reconnect, which lets Hub.Register's
// same-ID dedup close the previous connection for that guest instead of
// leaving it registered as a ghost peer.
func guestIDFromToken(token string) int64 {
	sum := sha256.Sum256([]byte(token))
	n := binary.BigEndian.Uint64(sum[:8]) % (1 << 50)
	return -int64(n) - 1 // always negative, never 0
}

func HandleWebSocket(w http.ResponseWriter, r *http.Request) {
	var client *Client

	isGuestMode := r.URL.Query().Get("guest") == "1"

	user := auth.UserFromRequest(r)
	if user != nil && !isGuestMode {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			logger.Info("websocket upgrade error: %v", err)
			return
		}
		client = &Client{
			UserID:       user.ID,
			Username:     user.Username,
			IsAdmin:      user.IsAdmin,
			Conn:         conn,
			Send:         make(chan []byte, 1024),
			SendPriority: make(chan []byte, 64),
			SendMedia:    make(chan []byte, 64),
		}
	} else {
		// Try guest session (cookie or query param for mobile compatibility)
		guestToken := ""
		if cookie, err := r.Cookie("guest_session"); err == nil && cookie.Value != "" {
			guestToken = cookie.Value
		}
		if guestToken == "" {
			guestToken = r.URL.Query().Get("token")
		}
		if guestToken == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gs, err := channel.ValidateGuestSession(guestToken)
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			logger.Info("websocket upgrade error: %v", err)
			return
		}
		// Derive guest ID deterministically from the (stable) guest session
		// token so a reconnecting guest maps to the same UserID every time.
		// Register()'s same-ID dedup then closes the old connection instead
		// of leaving a ghost peer behind until the pong timeout.
		guestID := guestIDFromToken(guestToken)
		client = &Client{
			UserID:         guestID,
			Username:       gs.GuestName + " (guest)",
			IsGuest:        true,
			GuestChannelID: gs.ChannelID,
			guestToken:     guestToken,
			Conn:           conn,
			Send:           make(chan []byte, 1024),
			SendPriority:   make(chan []byte, 64),
			SendMedia:      make(chan []byte, 64),
		}
	}

	replaced := GlobalHub.Register(client)
	if replaced {
		// The new connection owns this user now. Tear down the displaced
		// window call before its replacement starts reading messages.
		removeUserFromAllWatchers(client.UserID)
		if chID := channel.Leave(client.UserID); chID > 0 {
			cleanupWebRTC(chID, client.UserID)
			clearPreviewIfSharer(chID, client.UserID)
			channelUsersChanged(chID)
			broadcastPresence()
		}
	}

	// Send current presence to new client
	states := channel.GetAllChannelStates()
	if client.IsGuest {
		states = guestStates(states, client.GuestChannelID)
	}
	presenceData, _ := json.Marshal(map[string]any{
		"type":     "presence",
		"channels": states,
	})
	GlobalHub.SendTo(client.UserID, presenceData)

	go client.writePump()
	go client.readPump()
}

func (c *Client) writePump() {
	pingTicker := time.NewTicker(pingPeriod)
	var err error
	defer func() {
		pingTicker.Stop()
		var netErr net.Error
		switch {
		case errors.As(err, &netErr) && netErr.Timeout():
			c.closeWith(fmt.Sprintf("write timeout (%s)", writeWait), true)
		case err != nil:
			c.closeWith(fmt.Sprintf("write error: %v", err), true)
		}
		c.Conn.Close()
	}()
	for {
		select {
		case msg, ok := <-c.Send:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				c.Conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err = c.Conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case msg, ok := <-c.SendPriority:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				return
			}
			if err = c.Conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case media, ok := <-c.SendMedia:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				return
			}
			if err = c.Conn.WriteMessage(websocket.BinaryMessage, media); err != nil {
				return
			}
		case <-pingTicker.C:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err = c.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *Client) readPump() {
	var readErr error
	defer func() {
		isCurrent := GlobalHub.Unregister(c)
		c.Conn.Close()
		// A replacement connection has already taken ownership and performed
		// cleanup. The displaced read pump must not remove the new session.
		if !isCurrent {
			return
		}
		if chID := channel.GetUserChannel(c.UserID); chID > 0 && c.unexpectedDrop(readErr) {
			holdAfterDrop(c, chID)
			return
		}
		chID := channel.Leave(c.UserID)
		if chID > 0 {
			cleanupWebRTC(chID, c.UserID)
			clearPreviewIfSharer(chID, c.UserID)
			channelUsersChanged(chID)
		}
		broadcastPresence()
	}()

	c.Conn.SetReadLimit(maxMessageSize)
	c.Conn.SetReadDeadline(time.Now().Add(pongWait))
	c.Conn.SetPongHandler(func(string) error {
		c.Conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})
	wsLimiter := rate.NewLimiter(30, 200) // 30 msg/s, burst 200 (ICE candidate storms during restart)

	for {
		msgType, raw, err := c.Conn.ReadMessage()
		if err != nil {
			c.logDisconnect(err)
			readErr = err
			return
		}

		if !wsLimiter.Allow() {
			// A recorded WebM stream cannot skip bytes, nor miss the
			// announcement of a new stream: its chunks would be appended to
			// the previous stream's file.
			if msgType == websocket.BinaryMessage && len(raw) > 0 && raw[0] == 0x01 ||
				msgType == websocket.TextMessage && bytes.Contains(raw, []byte(`"ws_media_stream"`)) {
				mediaChunkLost(c)
			}
			c.logDrop("signaling: user %d (%s) over the message rate limit, dropping messages", c.UserID, c.Username)
			continue
		}

		if msgType == websocket.BinaryMessage {
			handleBinaryMedia(c, raw)
			continue
		}

		var msg Message
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}

		handleMessage(c, msg)
	}
}

// reconnectGrace is how long a user whose connection dropped keeps their
// place in a call. Phone browsers lose the WebSocket when minimized or
// locked; coming back within it hides the drop from everyone else.
const reconnectGrace = 2 * time.Minute

var (
	droppedMu sync.Mutex
	dropped   = map[int64]*Client{} // userID -> connection that dropped in a call
)

// unexpectedDrop tells a lost connection (network, a frozen phone browser)
// from a close the user or the server meant.
func (c *Client) unexpectedDrop(err error) bool {
	if r := c.closeReason.Load(); r != nil {
		return r.warn
	}
	return !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway)
}

// holdAfterDrop keeps a dropped user in their call for reconnectGrace. Their
// media ends now: the client builds a new PeerConnection when it returns.
func holdAfterDrop(c *Client, chID int64) {
	cleanupWebRTC(chID, c.UserID)
	clearPreviewIfSharer(chID, c.UserID)
	droppedMu.Lock()
	dropped[c.UserID] = c
	droppedMu.Unlock()
	logger.Info("signaling: holding %s in channel %d for reconnect", c.Username, chID)
	time.AfterFunc(reconnectGrace, func() { leaveAfterDrop(c) })
}

// leaveAfterDrop ends the call of a user who did not come back in time.
// A newer connection that took the call over, or dropped in turn, owns it.
func leaveAfterDrop(c *Client) {
	droppedMu.Lock()
	if dropped[c.UserID] != c {
		droppedMu.Unlock()
		return
	}
	delete(dropped, c.UserID)
	chID := channel.Leave(c.UserID)
	droppedMu.Unlock()
	logger.Info("signaling: %s reconnect grace expired, leaving", c.Username)
	if chID > 0 {
		channelUsersChanged(chID)
		broadcastPresence()
	}
}

// resumeAfterDrop hands a dropped user's call over to their new connection.
func resumeAfterDrop(userID int64) {
	droppedMu.Lock()
	c := dropped[userID]
	delete(dropped, userID)
	droppedMu.Unlock()
	if c != nil {
		logger.Info("signaling: %s resumed call after drop", c.Username)
	}
}

// handleBinaryMedia relays binary audio/video frames to other clients in the same channel.
// Frame format: [1 byte type][payload]
// Type: 0x01=audio, 0x02=video
// Server prepends sender userID (8 bytes big-endian) before relaying.
func handleBinaryMedia(c *Client, raw []byte) {
	if len(raw) < 2 {
		return
	}

	chID := channel.GetUserChannel(c.UserID)
	if chID == 0 {
		return
	}

	if raw[0] == 0x01 {
		recordMediaChunk(c, chID, raw[1:])
	}

	// Build relay frame: [1 byte type][8 bytes userID][payload]
	frame := make([]byte, 9+len(raw)-1)
	frame[0] = raw[0] // media type
	binary.BigEndian.PutUint64(frame[1:9], uint64(c.UserID))
	copy(frame[9:], raw[1:]) // payload

	// Send to all other clients in the channel
	users := channel.GetUsers(chID)
	GlobalHub.mu.RLock()
	for _, u := range users {
		if u.ID == c.UserID {
			continue
		}
		if client, ok := GlobalHub.clients[u.ID]; ok {
			select {
			case client.SendMedia <- frame:
			default:
				// drop if slow
			}
		}
	}
	GlobalHub.mu.RUnlock()
}

var guestForbidden = map[string]bool{
	"chat_message":         true,
	"chat_reaction":        true,
	"voice_reaction":       true,
	"huddle_invite":        true,
	"huddle_invite_others": true,
	"huddle_end":           true,
	"screen_preview":       true,
	"watch_channels":       true,
	"peek_history":         true,
	"huddle_decline":       true,
}

func handleMessage(c *Client, msg Message) {
	if c.IsGuest && guestForbidden[msg.Type] {
		return
	}
	switch msg.Type {
	case "join_channel":
		var p struct {
			ChannelID int64 `json:"channel_id"`
		}
		json.Unmarshal(msg.Payload, &p)

		// Guests can only join their assigned channel
		if c.IsGuest && p.ChannelID != c.GuestChannelID {
			errMsg, _ := json.Marshal(map[string]any{
				"type":  "error",
				"error": "access_denied",
				"text":  "Guests can only join their invited channel",
			})
			GlobalHub.SendTo(c.UserID, errMsg)
			return
		}

		// An ended or expired meeting lets nobody back in, members included.
		if ch, err := channel.GetByID(p.ChannelID); err == nil && ch.MeetingEnded() {
			errMsg, _ := json.Marshal(map[string]any{
				"type":  "error",
				"error": "meeting_ended",
				"text":  "This meeting has ended",
			})
			GlobalHub.SendTo(c.UserID, errMsg)
			return
		}

		// Check access for private channels
		if !c.IsGuest && !channel.CanJoin(p.ChannelID, c.UserID, c.IsAdmin) {
			errMsg, _ := json.Marshal(map[string]any{
				"type":  "error",
				"error": "access_denied",
				"text":  "You don't have access to this private channel",
			})
			GlobalHub.SendTo(c.UserID, errMsg)
			return
		}

		removeChatWatcher(p.ChannelID, c.UserID)
		channel.MarkChannelRead(c.UserID, p.ChannelID)

		resumeAfterDrop(c.UserID)
		oldCh := channel.GetUserChannel(c.UserID)
		if oldCh > 0 {
			cleanupWebRTC(oldCh, c.UserID)
			clearPreviewIfSharer(oldCh, c.UserID)
		}
		// Rejoining the same call (a reconnect) keeps the membership as is:
		// the others see no leave and join.
		if oldCh != p.ChannelID {
			channel.Join(p.ChannelID, c.UserID, c.Username)
		}

		if oldCh > 0 && oldCh != p.ChannelID {
			channelUsersChanged(oldCh)
			leftCall(oldCh)
		}
		broadcastChannelUpdate(p.ChannelID)
		broadcastPresence()

		joinedCall(c, p.ChannelID)
		sendRecordingState(c, p.ChannelID)

		// Send current screen preview to the joining user if one exists
		previewMu.RLock()
		if preview, ok := channelPreviews[p.ChannelID]; ok {
			GlobalHub.SendTo(c.UserID, preview)
		}
		previewMu.RUnlock()

		// Send chat history to joining user
		if history, err := database.GetChatHistory(p.ChannelID, 50); err == nil && len(history) > 0 {
			ids := make([]string, 0, len(history))
			for _, m := range history {
				ids = append(ids, m.ID)
			}
			reactions, _ := database.GetReactionsForMessages(ids)
			historyMsg, _ := json.Marshal(map[string]any{
				"type":      "chat_history",
				"messages":  history,
				"reactions": reactions,
			})
			GlobalHub.SendTo(c.UserID, historyMsg)
		}

	case "watch_channels":
		var p struct {
			ChannelIDs []int64 `json:"channel_ids"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil {
			return
		}
		ids := p.ChannelIDs
		if len(ids) > 200 {
			ids = ids[:200]
		}
		for _, cid := range ids {
			if cid > 0 && channel.CanJoin(cid, c.UserID, c.IsAdmin) {
				addChatWatcher(cid, c.UserID)
			}
		}

	case "peek_history":
		var p struct {
			ChannelID int64 `json:"channel_id"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || p.ChannelID == 0 {
			return
		}
		if !channel.CanJoin(p.ChannelID, c.UserID, c.IsAdmin) {
			return
		}
		addChatWatcher(p.ChannelID, c.UserID)
		channel.MarkChannelRead(c.UserID, p.ChannelID)
		if history, err := database.GetChatHistory(p.ChannelID, 50); err == nil && len(history) > 0 {
			ids := make([]string, 0, len(history))
			for _, m := range history {
				ids = append(ids, m.ID)
			}
			reactions, _ := database.GetReactionsForMessages(ids)
			historyMsg, _ := json.Marshal(map[string]any{
				"type":      "chat_history",
				"messages":  history,
				"reactions": reactions,
			})
			GlobalHub.SendTo(c.UserID, historyMsg)
		}

	case "leave_channel":
		chID := channel.Leave(c.UserID)
		if chID > 0 {
			cleanupWebRTC(chID, c.UserID)
			clearPreviewIfSharer(chID, c.UserID)
			channelUsersChanged(chID)
			leftCall(chID)
		}
		broadcastPresence()

	case "mute":
		var p struct {
			Muted bool `json:"muted"`
		}
		json.Unmarshal(msg.Payload, &p)
		channel.SetMuted(c.UserID, p.Muted)
		chID := channel.GetUserChannel(c.UserID)
		if chID > 0 {
			broadcastChannelUpdate(chID)
		}

	case "force_mute":
		// Admin or channel creator can force-mute another user
		var p struct {
			UserID int64 `json:"user_id"`
		}
		json.Unmarshal(msg.Payload, &p)
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		if !c.IsAdmin && !channel.CanManage(chID, c.UserID, false) {
			return
		}
		// Target must be in the caller's channel, not anywhere else
		if channel.GetUserChannel(p.UserID) != chID {
			return
		}
		channel.SetMuted(p.UserID, true)
		if chID > 0 {
			// Notify the muted user
			notif, _ := json.Marshal(map[string]any{
				"type": "force_muted",
			})
			GlobalHub.SendTo(p.UserID, notif)
			broadcastChannelUpdate(chID)
		}

	case "speaking":
		var p struct {
			Speaking bool `json:"speaking"`
		}
		json.Unmarshal(msg.Payload, &p)
		channel.SetSpeaking(c.UserID, p.Speaking)
		chID := channel.GetUserChannel(c.UserID)
		if chID > 0 {
			broadcastChannelUpdate(chID)
		}

	case "client_log":
		// Why a client rebuilt or restarted its call: a phone's console is
		// out of reach, so the reason is logged here.
		if c.UserID == 0 {
			return
		}
		var p struct {
			Reason string `json:"reason"`
		}
		json.Unmarshal(msg.Payload, &p)
		now := time.Now().UnixNano()
		last := c.lastClientLog.Load()
		if now-last < int64(clientLogInterval) || !c.lastClientLog.CompareAndSwap(last, now) {
			return
		}
		if r := []rune(p.Reason); len(r) > clientLogMaxLen {
			p.Reason = string(r[:clientLogMaxLen])
		}
		logger.Info("client: user %d (%s): %q", c.UserID, c.Username, p.Reason)

	case "webrtc_offer":
		var p struct {
			SDP   string `json:"sdp"`
			Reset bool   `json:"reset"` // first offer of a new client PeerConnection
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil {
			logger.Warn("signaling: bad webrtc_offer from user %d: %v", c.UserID, err)
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetOrCreateSFU(chID, func(userID int64, data []byte) {
			GlobalHub.SendToPriority(userID, data)
		})
		if p.Reset {
			// The old server peer belongs to a PeerConnection the client
			// has thrown away; applying the new offer to it would fail.
			sfu.RemovePeer(c.UserID)
		}
		if err := sfu.HandleOffer(c.UserID, c.Username, p.SDP); err != nil {
			logger.Error("signaling: webrtc offer failed for user %d: %v", c.UserID, err)
		}
		// Clear preview if the renegotiation removed the video track
		if !rtc.SDPHasVideoSending(p.SDP) {
			clearPreviewIfSharer(chID, c.UserID)
		}

	case "webrtc_answer":
		var p struct {
			SDP string `json:"sdp"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil {
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetOrCreateSFU(chID, func(userID int64, data []byte) {
			GlobalHub.SendToPriority(userID, data)
		})
		if err := sfu.HandleAnswer(c.UserID, p.SDP); err != nil {
			logger.Error("signaling: webrtc answer failed for user %d: %v", c.UserID, err)
		}

	case "camera_on":
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetSFU(chID)
		if sfu != nil {
			sfu.SetExpectCamera(c.UserID, true)
			sfu.RequestKeyframe(c.UserID, "camera")
			logger.Info("signaling: user %d expectCamera=true", c.UserID)
		}
		// Notify other clients (not the sender: their own client has no
		// remote tile for itself)
		camOnMsg, _ := json.Marshal(map[string]any{
			"type":    "camera_on",
			"user_id": c.UserID,
		})
		GlobalHub.BroadcastToChannelExcept(chID, c.UserID, camOnMsg)

	case "camera_off":
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetSFU(chID)
		if sfu != nil {
			sfu.SetExpectCamera(c.UserID, false)
			logger.Info("signaling: user %d expectCamera=false", c.UserID)
		}
		// Notify other clients to remove camera
		msg, _ := json.Marshal(map[string]any{
			"type":    "camera_off",
			"user_id": c.UserID,
		})
		GlobalHub.BroadcastToChannel(chID, msg)

	case "screen_on":
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetSFU(chID)
		if sfu != nil {
			sfu.SetExpectScreen(c.UserID, true)
			sfu.RequestKeyframe(c.UserID, "screen")
			logger.Info("signaling: user %d expectScreen=true", c.UserID)
		}
		screenOnMsg, _ := json.Marshal(map[string]any{
			"type":    "screen_on",
			"user_id": c.UserID,
		})
		GlobalHub.BroadcastToChannel(chID, screenOnMsg)

	case "screen_off":
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetSFU(chID)
		if sfu != nil {
			sfu.SetExpectScreen(c.UserID, false)
			logger.Info("signaling: user %d expectScreen=false", c.UserID)
		}
		screenOffMsg, _ := json.Marshal(map[string]any{
			"type":    "screen_off",
			"user_id": c.UserID,
		})
		GlobalHub.BroadcastToChannel(chID, screenOffMsg)
		clearPreviewIfSharer(chID, c.UserID)

	case "media_track":
		// Client tells us which kind ("camera"|"screen") a given outgoing
		// MediaStream id maps to, before adding the track and renegotiating.
		// This makes per-track classification on the SFU unambiguous when
		// multiple video tracks are added in the same renegotiation.
		var p struct {
			StreamID string `json:"stream_id"`
			Kind     string `json:"kind"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil {
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetSFU(chID)
		if sfu != nil {
			sfu.SetStreamKind(c.UserID, p.StreamID, p.Kind)
			logger.Info("signaling: user %d media_track stream=%q kind=%q", c.UserID, p.StreamID, p.Kind)
		}

	case "recording_start":
		handleRecordingStart(c)

	case "recording_stop":
		handleRecordingStop(c)

	case "ws_media_mode":
		c.wsMedia.Store(true)
		logger.Debug("signaling: user %d switched to WS media transport", c.UserID)

	case "ws_media_stream":
		var p struct {
			MIME string `json:"mime"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err == nil {
			startMediaStream(c, p.MIME)
		}

	case "chat_message":
		var p struct {
			Text      string `json:"text"`
			ChannelID int64  `json:"channel_id"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || p.Text == "" {
			return
		}
		// Limit message length
		text := p.Text
		if len(text) > 2000 {
			text = text[:2000]
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 && p.ChannelID > 0 {
			if channel.CanJoin(p.ChannelID, c.UserID, c.IsAdmin) {
				chID = p.ChannelID
			}
		}
		if chID == 0 {
			return
		}
		// Generate message ID for reactions
		now := time.Now()
		msgID := fmt.Sprintf("%d-%d", c.UserID, now.UnixMilli())
		ts := now.Unix()

		// Save to database
		if err := database.SaveChatMessage(database.ChatMessage{
			ID:        msgID,
			ChannelID: chID,
			UserID:    c.UserID,
			Username:  c.Username,
			Text:      text,
			CreatedAt: ts,
		}); err != nil {
			logger.Error("signaling: failed to save chat message: %v", err)
		}

		chatMsg, _ := json.Marshal(map[string]any{
			"type":       "chat_message",
			"id":         msgID,
			"user_id":    c.UserID,
			"username":   c.Username,
			"text":       text,
			"channel_id": chID,
			"timestamp":  ts,
		})
		GlobalHub.BroadcastChatToChannel(chID, chatMsg)

	case "chat_reaction":
		var p struct {
			MessageID string `json:"message_id"`
			Emoji     string `json:"emoji"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || p.MessageID == "" || p.Emoji == "" {
			return
		}
		// Limit emoji length
		if len(p.Emoji) > 16 {
			return
		}
		// Look up the channel the message actually belongs to (not the caller's
		// current voice channel) so chat-only watchers can react and so we can
		// verify the caller has access to that channel.
		msgChID, err := database.GetMessageChannel(p.MessageID)
		if err != nil || msgChID == 0 {
			return
		}
		if !channel.CanJoin(msgChID, c.UserID, c.IsAdmin) {
			return
		}
		chID := msgChID
		inserted, err := database.AddChatReaction(database.ChatReaction{
			MessageID: p.MessageID,
			UserID:    c.UserID,
			Username:  c.Username,
			Emoji:     p.Emoji,
		}, time.Now().Unix())
		if err != nil {
			logger.Error("signaling: failed to add chat reaction: %v", err)
			return
		}
		if !inserted {
			if err := database.RemoveChatReaction(p.MessageID, c.UserID, p.Emoji); err != nil {
				logger.Error("signaling: failed to remove chat reaction: %v", err)
				return
			}
			removeMsg, _ := json.Marshal(map[string]any{
				"type":       "chat_reaction_remove",
				"message_id": p.MessageID,
				"user_id":    c.UserID,
				"emoji":      p.Emoji,
				"channel_id": chID,
			})
			GlobalHub.BroadcastChatToChannel(chID, removeMsg)
			return
		}
		reactionMsg, _ := json.Marshal(map[string]any{
			"type":       "chat_reaction",
			"message_id": p.MessageID,
			"user_id":    c.UserID,
			"username":   c.Username,
			"emoji":      p.Emoji,
			"channel_id": chID,
		})
		GlobalHub.BroadcastChatToChannel(chID, reactionMsg)

	case "voice_reaction":
		var p struct {
			Emoji string `json:"emoji"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || p.Emoji == "" {
			return
		}
		if len(p.Emoji) > 16 {
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		vrMsg, _ := json.Marshal(map[string]any{
			"type":       "voice_reaction",
			"user_id":    c.UserID,
			"username":   c.Username,
			"emoji":      p.Emoji,
			"channel_id": chID,
		})
		GlobalHub.BroadcastToChannel(chID, vrMsg)

	case "huddle_invite":
		var p struct {
			ToUserID int64 `json:"to_user_id"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || p.ToUserID == 0 || p.ToUserID == c.UserID {
			return
		}
		if !huddleInviteAllowed(c.UserID, p.ToUserID) {
			return
		}
		ch, err := channel.OpenDM(c.UserID, p.ToUserID)
		if err != nil {
			logger.Error("huddle: failed to open DM: %v", err)
			return
		}
		alreadyIn := false
		for _, u := range channel.GetUsers(ch.ID) {
			if u.ID == p.ToUserID {
				alreadyIn = true
				break
			}
		}
		if alreadyIn {
			ackMsg, _ := json.Marshal(map[string]any{
				"type":         "huddle_started",
				"to_user_id":   p.ToUserID,
				"channel_id":   ch.ID,
				"channel_name": ch.Name,
			})
			GlobalHub.SendTo(c.UserID, ackMsg)
			return
		}
		now := time.Now()
		channel.UpdateDMHuddleTime(c.UserID, p.ToUserID, now.Unix())

		sysID := fmt.Sprintf("sys-%d-%d", c.UserID, now.UnixMilli())
		sysText := "📞 " + c.Username + " started a huddle"
		_ = database.SaveChatMessage(database.ChatMessage{
			ID:        sysID,
			ChannelID: ch.ID,
			UserID:    c.UserID,
			Username:  c.Username,
			Text:      sysText,
			CreatedAt: now.Unix(),
			Kind:      "system",
		})
		sysMsg, _ := json.Marshal(map[string]any{
			"type":       "chat_message",
			"id":         sysID,
			"user_id":    c.UserID,
			"username":   c.Username,
			"text":       sysText,
			"channel_id": ch.ID,
			"timestamp":  now.Unix(),
			"kind":       "system",
		})
		GlobalHub.SendTo(c.UserID, sysMsg)
		GlobalHub.SendTo(p.ToUserID, sysMsg)
		inviteMsg, _ := json.Marshal(map[string]any{
			"type":         "huddle_invite",
			"from_user_id": c.UserID,
			"from_name":    c.Username,
			"channel_id":   ch.ID,
			"channel_name": ch.Name,
		})
		GlobalHub.SendToPriority(p.ToUserID, inviteMsg)
		ackMsg, _ := json.Marshal(map[string]any{
			"type":         "huddle_started",
			"to_user_id":   p.ToUserID,
			"channel_id":   ch.ID,
			"channel_name": ch.Name,
		})
		GlobalHub.SendTo(c.UserID, ackMsg)

	case "huddle_invite_others":
		var p struct {
			UserIDs []int64 `json:"user_ids"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || len(p.UserIDs) == 0 {
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		ch, err := channel.GetByID(chID)
		if err != nil {
			return
		}
		now := time.Now()

		if ch.IsDM {
			otherID := ch.DMUserA
			if otherID == c.UserID {
				otherID = ch.DMUserB
			}
			members := append([]int64{c.UserID, otherID}, p.UserIDs...)
			newCh, err := channel.CreateEphemeral("Group", c.UserID, 0, true)
			if err != nil {
				logger.Error("huddle: create group failed: %v", err)
				return
			}
			for _, uid := range members {
				if uid > 0 && uid != c.UserID {
					channel.AddMember(newCh.ID, uid)
				}
			}
			if otherID > 0 && otherID != c.UserID {
				moveMsg, _ := json.Marshal(map[string]any{
					"type":         "huddle_invite",
					"from_user_id": c.UserID,
					"from_name":    c.Username,
					"channel_id":   newCh.ID,
					"channel_name": newCh.Name,
				})
				GlobalHub.SendToPriority(otherID, moveMsg)
			}
			ackMsg, _ := json.Marshal(map[string]any{
				"type":         "huddle_started",
				"channel_id":   newCh.ID,
				"channel_name": newCh.Name,
			})
			GlobalHub.SendTo(c.UserID, ackMsg)

			for _, uid := range p.UserIDs {
				if uid == 0 || uid == c.UserID || uid == otherID {
					continue
				}
				invite, _ := json.Marshal(map[string]any{
					"type":         "huddle_invite",
					"from_user_id": c.UserID,
					"from_name":    c.Username,
					"channel_id":   newCh.ID,
					"channel_name": newCh.Name,
				})
				GlobalHub.SendToPriority(uid, invite)
			}
			return
		}

		// Adding members to a non-ephemeral private channel requires manage rights;
		// for ephemeral huddle channels any member can invite (that's the point).
		if !ch.IsEphemeral && !channel.CanManage(chID, c.UserID, c.IsAdmin) {
			errMsg, _ := json.Marshal(map[string]any{
				"type":  "error",
				"error": "access_denied",
				"text":  "Only channel owner can add members",
			})
			GlobalHub.SendTo(c.UserID, errMsg)
			return
		}

		for _, uid := range p.UserIDs {
			if uid == 0 || uid == c.UserID {
				continue
			}
			channel.AddMember(chID, uid)
			invite, _ := json.Marshal(map[string]any{
				"type":         "huddle_invite",
				"from_user_id": c.UserID,
				"from_name":    c.Username,
				"channel_id":   ch.ID,
				"channel_name": ch.Name,
			})
			GlobalHub.SendToPriority(uid, invite)

			added, _ := auth.GetUserByID(uid)
			addedName := "someone"
			if added != nil {
				addedName = added.Username
			}
			sysID := fmt.Sprintf("sys-add-%d-%d-%d", c.UserID, uid, now.UnixMilli())
			sysText := "👥 " + c.Username + " added " + addedName + " to the conversation"
			_ = database.SaveChatMessage(database.ChatMessage{
				ID:        sysID,
				ChannelID: chID,
				UserID:    c.UserID,
				Username:  c.Username,
				Text:      sysText,
				CreatedAt: now.Unix(),
				Kind:      "system",
			})
			sysMsg, _ := json.Marshal(map[string]any{
				"type":       "chat_message",
				"id":         sysID,
				"user_id":    c.UserID,
				"username":   c.Username,
				"text":       sysText,
				"channel_id": chID,
				"timestamp":  now.Unix(),
				"kind":       "system",
			})
			GlobalHub.BroadcastChatToChannel(chID, sysMsg)
		}

	case "huddle_end":
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		ch, err := channel.GetByID(chID)
		if err != nil {
			return
		}
		now := time.Now()
		sysID := fmt.Sprintf("sys-end-%d-%d", c.UserID, now.UnixMilli())
		sysText := "📞 " + c.Username + " ended the huddle"
		_ = database.SaveChatMessage(database.ChatMessage{
			ID:        sysID,
			ChannelID: chID,
			UserID:    c.UserID,
			Username:  c.Username,
			Text:      sysText,
			CreatedAt: now.Unix(),
			Kind:      "system",
		})
		sysMsg, _ := json.Marshal(map[string]any{
			"type":       "chat_message",
			"id":         sysID,
			"user_id":    c.UserID,
			"username":   c.Username,
			"text":       sysText,
			"channel_id": chID,
			"timestamp":  now.Unix(),
			"kind":       "system",
		})
		endMsg, _ := json.Marshal(map[string]any{
			"type":         "huddle_ended",
			"from_user_id": c.UserID,
			"from_name":    c.Username,
			"channel_id":   chID,
			"is_dm":        ch.IsDM,
		})
		if ch.IsDM {
			GlobalHub.SendTo(ch.DMUserA, sysMsg)
			GlobalHub.SendTo(ch.DMUserB, sysMsg)
			GlobalHub.SendTo(ch.DMUserA, endMsg)
			GlobalHub.SendTo(ch.DMUserB, endMsg)
		} else {
			GlobalHub.BroadcastChatToChannel(chID, sysMsg)
			GlobalHub.BroadcastChatToChannel(chID, endMsg)
		}

	case "huddle_decline":
		var p struct {
			FromUserID int64 `json:"from_user_id"`
			ChannelID  int64 `json:"channel_id"`
			Missed     bool  `json:"missed"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || p.FromUserID == 0 || p.ChannelID == 0 {
			return
		}
		// Only the actual recipient of a DM call may decline it; this prevents
		// any authenticated user from forging "missed call" system messages
		// or spamming decline notices to arbitrary users.
		ch, err := channel.GetByID(p.ChannelID)
		if err != nil || !ch.IsDM {
			return
		}
		if c.UserID != ch.DMUserA && c.UserID != ch.DMUserB {
			return
		}
		if p.FromUserID != ch.DMUserA && p.FromUserID != ch.DMUserB {
			return
		}
		if p.FromUserID == c.UserID {
			return
		}
		declineMsg, _ := json.Marshal(map[string]any{
			"type":         "huddle_declined",
			"from_user_id": c.UserID,
			"from_name":    c.Username,
			"channel_id":   p.ChannelID,
			"missed":       p.Missed,
		})
		GlobalHub.SendToPriority(p.FromUserID, declineMsg)

		// Only persist a system message for actually-missed calls; an explicit
		// "Dismiss" by the recipient should not pollute chat history.
		if p.Missed {
			now := time.Now()
			fromUser, _ := auth.GetUserByID(p.FromUserID)
			fromUsername := "user"
			if fromUser != nil {
				fromUsername = fromUser.Username
			}
			text := "❌ Missed call from " + fromUsername
			sysID := fmt.Sprintf("sys-miss-%d-%d", c.UserID, now.UnixMilli())
			_ = database.SaveChatMessage(database.ChatMessage{
				ID:        sysID,
				ChannelID: p.ChannelID,
				UserID:    p.FromUserID,
				Username:  fromUsername,
				Text:      text,
				CreatedAt: now.Unix(),
				Kind:      "system",
			})
			sysMsg, _ := json.Marshal(map[string]any{
				"type":       "chat_message",
				"id":         sysID,
				"user_id":    p.FromUserID,
				"username":   fromUsername,
				"text":       text,
				"channel_id": p.ChannelID,
				"timestamp":  now.Unix(),
				"kind":       "system",
			})
			GlobalHub.BroadcastChatToChannel(p.ChannelID, sysMsg)
		}

	case "clear_chat":
		if !c.IsAdmin {
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		database.ClearChannelMessages(chID)
		clearMsg, _ := json.Marshal(map[string]any{
			"type":       "chat_cleared",
			"channel_id": chID,
		})
		GlobalHub.BroadcastChatToChannel(chID, clearMsg)

	case "screen_preview":
		var p struct {
			Image string `json:"image"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil || p.Image == "" {
			return
		}
		// Limit preview size to 100KB to prevent memory abuse
		if len(p.Image) > 100*1024 {
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		broadcastMsg, _ := json.Marshal(map[string]any{
			"type":     "screen_preview",
			"user_id":  c.UserID,
			"username": c.Username,
			"payload":  map[string]string{"image": p.Image},
		})
		previewMu.Lock()
		channelPreviews[chID] = broadcastMsg
		previewMu.Unlock()
		// Broadcast to all channel members except the sender
		users := channel.GetUsers(chID)
		GlobalHub.mu.RLock()
		for _, u := range users {
			if u.ID == c.UserID {
				continue
			}
			if client, ok := GlobalHub.clients[u.ID]; ok {
				client.queue(broadcastMsg)
			}
		}
		GlobalHub.mu.RUnlock()

	case "ice_candidate":
		var p struct {
			Candidate json.RawMessage `json:"candidate"`
		}
		if err := json.Unmarshal(msg.Payload, &p); err != nil {
			return
		}
		chID := channel.GetUserChannel(c.UserID)
		if chID == 0 {
			return
		}
		sfu := rtc.GetOrCreateSFU(chID, func(userID int64, data []byte) {
			GlobalHub.SendToPriority(userID, data)
		})
		if err := sfu.HandleICECandidate(c.UserID, p.Candidate); err != nil {
			logger.Warn("signaling: ice candidate failed for user %d: %v", c.UserID, err)
		}
	}
}

// cleanupWebRTC ends a user's media in a call they are leaving: their SFU
// peer and their WebSocket audio file, if the call is being recorded.
func cleanupWebRTC(channelID int64, userID int64) {
	endMediaStream(channelID, userID)
	sfu := rtc.GetSFU(channelID)
	if sfu == nil {
		return
	}
	sfu.RemovePeer(userID)
	rtc.RemoveSFU(channelID)
}

func broadcastChannelUpdate(channelID int64) {
	users := channel.GetUsers(channelID)
	data, _ := json.Marshal(map[string]any{
		"type":       "channel_users",
		"channel_id": channelID,
		"users":      users,
	})
	GlobalHub.BroadcastVisible(data, func(guestChannelID int64) []byte {
		if guestChannelID != channelID {
			return nil
		}
		return data
	})
}

func broadcastPresence() {
	states := channel.GetAllChannelStates()
	data, _ := json.Marshal(map[string]any{
		"type":     "presence",
		"channels": states,
	})
	GlobalHub.BroadcastVisible(data, func(guestChannelID int64) []byte {
		g, _ := json.Marshal(map[string]any{
			"type":     "presence",
			"channels": guestStates(states, guestChannelID),
		})
		return g
	})
}

func guestStates(states map[int64][]*channel.ConnectedUser, guestChannelID int64) map[int64][]*channel.ConnectedUser {
	out := map[int64][]*channel.ConnectedUser{}
	if users, ok := states[guestChannelID]; ok {
		out[guestChannelID] = users
	}
	return out
}

// KickFromChannel drops a user who lost access to a channel: ends their
// call there, stops chat delivery and tells the client to leave.
func KickFromChannel(channelID, userID int64) {
	removeChatWatcher(channelID, userID)
	if channel.GetUserChannel(userID) == channelID {
		channel.Leave(userID)
		cleanupWebRTC(channelID, userID)
		clearPreviewIfSharer(channelID, userID)
		channelUsersChanged(channelID)
		broadcastPresence()
	}
	msg, _ := json.Marshal(map[string]any{
		"type":       "channel_removed",
		"channel_id": channelID,
	})
	GlobalHub.SendToPriority(userID, msg)
}

// DisconnectUser closes the user's connection: a deactivated account, a
// guest sent out of a meeting.
func DisconnectUser(userID int64) {
	GlobalHub.mu.RLock()
	c := GlobalHub.clients[userID]
	GlobalHub.mu.RUnlock()
	if c != nil {
		c.closeWith("disconnected by server", false)
	}
}

// KickFromMeeting sends a participant out of a meeting (ADR-0002 §7): a
// guest loses their session, a signed-in user their membership, so the
// link has to let them in again (a locked meeting will not).
func KickFromMeeting(channelID, userID int64) {
	if userID < 0 {
		// A guest: end the session even if they are offline right now,
		// or they would come back with it.
		for _, token := range channel.GuestSessionTokens(channelID) {
			if guestIDFromToken(token) == userID {
				channel.DeleteGuestSession(token)
			}
		}
		GlobalHub.mu.RLock()
		c := GlobalHub.clients[userID]
		GlobalHub.mu.RUnlock()
		KickFromChannel(channelID, userID)
		if c != nil {
			c.closeWith("kicked from meeting", false)
		}
		return
	}
	channel.RemoveMember(channelID, userID)
	KickFromChannel(channelID, userID)
}

// RevokeAbsentMeetingGuests ends the sessions of guests who are not in the
// meeting's call now: after a new link or closing the meeting, someone who
// got in through a leaked link and left cannot come back (those inside
// stay).
func RevokeAbsentMeetingGuests(channelID int64) {
	present := map[int64]bool{}
	for _, u := range channel.GetUsers(channelID) {
		present[u.ID] = true
	}
	for _, token := range channel.GuestSessionTokens(channelID) {
		id := guestIDFromToken(token)
		if present[id] {
			continue
		}
		channel.DeleteGuestSession(token)
		DisconnectUser(id)
	}
}

// EndExpiredMeetings ends meetings whose link expired with people still in
// the call (ADR-0002 §7: the room lives as long as its link).
func EndExpiredMeetings() {
	for _, id := range channel.ExpiredOpenMeetings() {
		if err := channel.EndMeeting(id); err == nil {
			EndMeetingCall(id)
			logger.Info("meeting %d: link expired, ended", id)
		}
	}
}

// EndMeetingCall sends everyone out of an ended meeting and stops its
// recording.
func EndMeetingCall(channelID int64) {
	if recorder != nil {
		if err := recorder.Stop(channelID); err != nil && !errors.Is(err, recording.ErrNotRecording) {
			logger.Error("signaling: stop recording of ended meeting %d: %v", channelID, err)
		}
	}
	for _, u := range channel.GetUsers(channelID) {
		GlobalHub.mu.RLock()
		c := GlobalHub.clients[u.ID]
		GlobalHub.mu.RUnlock()
		KickFromChannel(channelID, u.ID)
		if c != nil && c.IsGuest {
			c.closeWith("meeting ended", false)
		}
	}
}

// ClearChannelPreview removes the stored screen preview for a channel (e.g. when channel is deleted).
func ClearChannelPreview(channelID int64) {
	previewMu.Lock()
	delete(channelPreviews, channelID)
	previewMu.Unlock()
}

// clearPreviewIfSharer clears the screen preview for a channel if the given user was the sharer.
func clearPreviewIfSharer(channelID int64, userID int64) {
	previewMu.Lock()
	stored, ok := channelPreviews[channelID]
	if !ok {
		previewMu.Unlock()
		return
	}
	// Check if the stored preview belongs to this user
	var preview struct {
		UserID int64 `json:"user_id"`
	}
	if err := json.Unmarshal(stored, &preview); err != nil || preview.UserID != userID {
		previewMu.Unlock()
		return
	}
	delete(channelPreviews, channelID)
	previewMu.Unlock()

	// Broadcast clear message to channel
	clearMsg, _ := json.Marshal(map[string]any{
		"type": "screen_preview_clear",
	})
	GlobalHub.BroadcastToChannel(channelID, clearMsg)
}
