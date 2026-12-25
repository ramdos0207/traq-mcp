package main

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

type channelRef struct {
	Channel string `json:"channel" jsonschema:"Exact #parent/channel path or UUID"`
}

func (t tools) channelTools() {
	tool(t, "get_channel", "Get channel information including topic, children and flags. Select another section for stats, viewers, subscribers, path or bots.", read, func(ctx context.Context, in struct {
		channelRef
		Page
		ExcludeDeleted bool   `json:"excludeDeleted,omitempty" jsonschema:"Exclude deleted posts from stats"`
		Section        string `json:"section,omitempty" jsonschema:"info (default), topic, path, stats, bots, subscribers or viewers"`
	}) (any, error) {
		id, err := t.channelID(ctx, in.Channel)
		if err != nil {
			return nil, err
		}
		path := "/channels/" + id
		switch in.Section {
		case "", "info":
			return t.channelDetails(ctx, id, in.Page)
		case "path", "topic":
			return t.fetch(ctx, path+"/"+in.Section, nil)
		case "stats":
			return t.stats(ctx, path+"/stats", url.Values{"exclude-deleted-messages": {strconv.FormatBool(in.ExcludeDeleted)}}, in.Page)
		case "bots", "viewers", "subscribers":
			return t.channelPeople(ctx, path+"/"+in.Section, in.Section, in.Page)
		default:
			return nil, errors.New("invalid channel section")
		}
	})
	tool(t, "list_pins", "Read pinned messages newest pin first with author, text, permalink, and who pinned them.", read, func(ctx context.Context, in struct {
		channelRef
		Page
	}) (any, error) {
		id, err := t.channelID(ctx, in.Channel)
		if err != nil {
			return nil, err
		}
		return t.pins(ctx, id, in.Page, 1800)
	})
	tool(t, "channel_events", "Channel history such as topic edits and membership events.", read, func(ctx context.Context, in struct {
		channelRef
		Window
	}) (any, error) {
		q, err := in.query()
		if err != nil {
			return nil, err
		}
		id, err := t.channelID(ctx, in.Channel)
		if err != nil {
			return nil, err
		}
		var items []object
		more, err := t.list(ctx, "/channels/"+id+"/events", q, &items)
		if err != nil {
			return nil, err
		}
		return listResult(items, more, in.Offset+len(items)), nil
	})
	tool(t, "list_dms", "List the Bot's DM channels with user names and IDs, optionally filtering by login.", read, func(ctx context.Context, in struct {
		Page
		Query string `json:"query,omitempty"`
	}) (any, error) {
		dms, err := t.dmChannels(ctx)
		if err != nil {
			return nil, err
		}
		users := t.names(ctx)
		out := make([]object, 0, len(dms))
		for _, dm := range dms {
			if matches(in.Query, users[dm.UserID]) {
				out = append(out, object{"channelId": dm.ID, "userId": dm.UserID, "user": users[dm.UserID]})
			}
		}
		return page(out, in.Page)
	})
	tool(t, "activity", "Recent public posts across channels from the last seven days. Optionally show one per channel.", read, func(ctx context.Context, in struct {
		Limit      int  `json:"limit,omitempty" jsonschema:"1-50 (default 20)"`
		PerChannel bool `json:"perChannel,omitempty"`
		Subscribed bool `json:"subscribedOnly,omitempty"`
	}) (any, error) {
		if in.Limit == 0 {
			in.Limit = 20
		}
		if in.Limit < 1 || in.Limit > 50 {
			return nil, errors.New("limit must be 1-50")
		}
		var items []message
		q := url.Values{"limit": {strconv.Itoa(in.Limit)}, "all": {strconv.FormatBool(!in.Subscribed)}, "per_channel": {strconv.FormatBool(in.PerChannel)}}
		if err := t.get(ctx, "/activity/timeline", q, &items); err != nil {
			return nil, err
		}
		return t.render(ctx, items, 700), nil
	})
	tool(t, "qall_rooms", "List active Qall voice rooms with participant names, optionally filtered by channel or user.", read, t.rooms)
	tool(t, "set_channel_topic", "Replace a public channel topic. An empty string clears it.", modify, func(ctx context.Context, in struct {
		channelRef
		Topic    string  `json:"topic"`
		Expected *string `json:"expectedTopic,omitempty" jsonschema:"Check the existing topic before updating"`
	}) (any, error) {
		if utf8.RuneCountInString(in.Topic) > 500 {
			return nil, errors.New("topic exceeds 500 characters")
		}
		id, err := t.channelID(ctx, in.Channel)
		if err != nil {
			return nil, err
		}
		path := "/channels/" + id + "/topic"
		if in.Expected != nil {
			var old struct{ Topic string }
			if err := t.get(ctx, path, nil, &old); err != nil {
				return nil, err
			}
			if old.Topic != *in.Expected {
				return nil, errors.New("topic changed; read it again")
			}
		}
		result, err := t.change(ctx, "PUT", path, nil, object{"topic": in.Topic})
		if err == nil {
			t.channels.invalidate()
		}
		return result, err
	})
	tool(t, "update_subscribers", "Turn channel notifications on or off for named users only. Affects other users; confirm the list first.", modify, func(ctx context.Context, in struct {
		channelRef
		On      []string `json:"on,omitempty" jsonschema:"@user names or IDs to enable"`
		Off     []string `json:"off,omitempty" jsonschema:"@user names or IDs to disable"`
		Confirm bool     `json:"confirm"`
	}) (any, error) {
		if err := confirm(in.Confirm); err != nil {
			return nil, err
		}
		if len(in.On)+len(in.Off) == 0 {
			return nil, errors.New("specify users in on or off")
		}
		id, err := t.channelID(ctx, in.Channel)
		if err != nil {
			return nil, err
		}
		on, err := t.userIDs(ctx, in.On)
		if err != nil {
			return nil, err
		}
		off, err := t.userIDs(ctx, in.Off)
		if err != nil {
			return nil, err
		}
		for _, v := range on {
			if slices.Contains(off, v) {
				return nil, errors.New("conflicting subscriptions")
			}
		}
		return t.change(ctx, "PATCH", "/channels/"+id+"/subscribers", nil, object{"on": on, "off": off})
	})
	if t.botID != "" {
		tool(t, "set_bot_membership", "Join or leave a public channel as the configured Bot.", modify, func(ctx context.Context, in struct {
			channelRef
			Join bool `json:"join"`
		}) (any, error) {
			id, err := t.channelID(ctx, in.Channel)
			if err != nil {
				return nil, err
			}
			action := "leave"
			if in.Join {
				action = "join"
			}
			return t.change(ctx, "POST", "/bots/"+t.botID+"/actions/"+action, nil, object{"channelId": id})
		})
	}
}

func (c *client) names(ctx context.Context) map[string]string {
	users, _ := c.allUsers(ctx)
	names := make(map[string]string, len(users))
	for _, u := range users {
		names[u.ID] = "@" + u.Name
	}
	return names
}

func (c *client) pins(ctx context.Context, id string, p Page, chars int) (object, error) {
	n, err := p.size()
	if err != nil {
		return nil, err
	}
	type pin struct {
		UserID   string
		PinnedAt time.Time
		Message  message
	}
	var pins []pin
	if err := c.get(ctx, "/channels/"+id+"/pins", nil, &pins); err != nil {
		return nil, err
	}
	slices.SortStableFunc(pins, func(a, b pin) int { return b.PinnedAt.Compare(a.PinnedAt) })
	start := min(len(pins), p.Offset)
	end := min(len(pins), start+n)
	selected := pins[start:end]
	msgs := make([]message, len(selected))
	for i, pin := range selected {
		msgs[i] = pin.Message
	}
	items := c.render(ctx, msgs, chars)
	rows := make([]object, len(items))
	if len(items) > 0 {
		names := c.names(ctx)
		for i, m := range items {
			by := names[selected[i].UserID]
			if by == "" {
				by = selected[i].UserID
			}
			rows[i] = object{"message": m, "pinnedBy": by, "pinnedAt": selected[i].PinnedAt}
		}
	}
	out := listResult(rows, end < len(pins), end)
	out["total"] = len(pins)
	return out, nil
}
