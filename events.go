package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Keep only identifiers, not the body of a potentially edited or deleted DM.
// Every reader owns its cursor; fetching an event never acknowledges it globally.
type botEvent struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Time      string `json:"time"`
	Message   string `json:"message,omitempty"`
	ChannelID string `json:"channelId,omitempty"`
	UserID    string `json:"userId,omitempty"`
	GroupID   string `json:"groupId,omitempty"`
	StampID   string `json:"stampId,omitempty"`
	TagID     string `json:"tagId,omitempty"`
}
type inbox struct {
	mu          sync.Mutex
	items       []botEvent
	changed     chan struct{}
	connected   bool
	disconnects int
}

func (b *inbox) signal() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *inbox) state(connected bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.connected == connected {
		return
	}
	if !connected {
		b.disconnects++
	}
	b.connected = connected
	b.signal()
}

func (b *inbox) push(item botEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.items) == cap(b.items) {
		b.items = slices.Delete(b.items, 0, 1)
	}
	b.items = append(b.items, item)
	b.signal()
}

type eventInput struct {
	ChannelID string   `json:"channelId,omitempty" jsonschema:"Only events carrying this channel UUID; resolve a path with get_channel"`
	After     string   `json:"after,omitempty" jsonschema:"Previous nextCursor to resume, or now to only wait for new events"`
	Types     []string `json:"types,omitempty" jsonschema:"Optional traQ event names, e.g. MESSAGE_CREATED, DIRECT_MESSAGE_CREATED"`
	Limit     int      `json:"limit,omitempty" jsonschema:"1-100, default 20"`
	Wait      int      `json:"waitSeconds,omitempty" jsonschema:"Wait up to 20 seconds if no items available"`
}

func (b *inbox) read(ctx context.Context, in eventInput) (any, error) {
	if in.ChannelID != "" && !uuid.MatchString(in.ChannelID) {
		return nil, errors.New("use a channel UUID from get_channel")
	}
	size, err := (Page{Limit: in.Limit}).size()
	if err != nil {
		return nil, err
	}
	if in.Wait < 0 || in.Wait > 20 || len(in.Types) > 50 {
		return nil, errors.New("expected waitSeconds 0-20 and up to 50 event types")
	}
	timeout := time.NewTimer(time.Duration(in.Wait) * time.Second)
	defer timeout.Stop()
	for {
		b.mu.Lock()
		rows := slices.Clone(b.items)
		connected, disconnects, changed := b.connected, b.disconnects, b.changed
		b.mu.Unlock()
		start := 0
		gap := false
		if in.After == "now" {
			start = len(rows)
			in.After = ""
			if start > 0 {
				in.After = rows[start-1].ID
			}
		} else if in.After != "" {
			start = slices.IndexFunc(rows, func(e botEvent) bool { return e.ID == in.After }) + 1
			gap = start == 0
		}
		out := make([]botEvent, 0, size)
		cursor := in.After
		more := false
		for _, item := range rows[start:] {
			if (in.ChannelID == "" || strings.EqualFold(in.ChannelID, item.ChannelID)) && (len(in.Types) == 0 || slices.Contains(in.Types, item.Type)) {
				if len(out) == size {
					more = true
					break
				}
				out = append(out, item)
			}
			cursor = item.ID
		}
		result := object{"items": out, "nextCursor": cursor, "hasMore": more, "cursorExpired": gap, "connected": connected, "disconnects": disconnects}
		if gap || len(out) > 0 || in.Wait == 0 || !connected {
			return result, nil
		}
		in.After = cursor
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return result, nil
		case <-changed:
		}
	}
}

func (c *client) watch(ctx context.Context) {
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		c.stream(ctx)
		c.events.state(false)
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(60*time.Second, 2*delay)
		}
	}
}

func (c *client) stream(ctx context.Context) {
	address := "wss://" + strings.TrimPrefix(c.origin, "https://") + "/api/v3/bots/ws"
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, address, http.Header{"Authorization": {"Bearer " + c.token}})
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetReadLimit(1 << 20)
	// traQ sends a ping every 54s; count those as keep-alive on quiet channels.
	refresh := func() { conn.SetReadDeadline(time.Now().Add(100 * time.Second)) }
	ping := conn.PingHandler()
	conn.SetPingHandler(func(payload string) error { refresh(); return ping(payload) })
	c.events.state(true)
	for {
		refresh()
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var packet struct {
			Type, ReqID string
			Body        struct {
				EventTime, MessageID, GroupID, TagID, ID string
				Message                                  struct {
					ID, ChannelID, UserID string
					User                  struct{ ID string }
				}
				Channel, User, Group struct{ ID string }
				GroupMember          struct{ UserID, GroupID string }
			}
		}
		if json.Unmarshal(data, &packet) != nil || !uuid.MatchString(packet.ReqID) || packet.Type == "PING" {
			continue
		}
		p := packet.Body
		e := botEvent{ID: packet.ReqID, Type: packet.Type, Time: p.EventTime, TagID: p.TagID,
			ChannelID: firstID(p.Message.ChannelID, p.Channel.ID), UserID: firstID(p.Message.User.ID, p.Message.UserID, p.User.ID, p.GroupMember.UserID),
			GroupID: firstID(p.Group.ID, p.GroupID, p.GroupMember.GroupID)}
		if id := firstID(p.Message.ID, p.MessageID); id != "" {
			e.Message = c.origin + "/messages/" + id
		}
		if strings.HasPrefix(e.Type, "STAMP_") {
			e.StampID = firstID(p.ID)
		}
		c.events.push(e)
	}
}

func firstID(ids ...string) string {
	for _, s := range ids {
		if uuid.MatchString(s) {
			return s
		}
	}
	return ""
}
