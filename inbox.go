package main

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"time"
)

type inboxInput struct {
	Since         string `json:"since,omitempty" jsonschema:"RFC3339 or YYYY-MM-DD JST. Defaults to 24 hours ago"`
	Until         string `json:"until,omitempty" jsonschema:"RFC3339 or YYYY-MM-DD JST. Defaults to now"`
	Limit         int    `json:"limit,omitempty" jsonschema:"1-50 newest posts per source, default 10"`
	IncludeGroups bool   `json:"includeGroups,omitempty" jsonschema:"Include mentions of groups the Bot belongs to"`
	DMs           bool   `json:"includeDMs,omitempty" jsonschema:"Also read recent Bot DMs. Off by default"`
	DMOffset      int    `json:"dmOffset,omitempty" jsonschema:"Resume the next ten DM channels using nextDMOffset"`
}

type dmEntry struct{ ID, UserID string }

func (c *client) dmChannels(ctx context.Context) ([]dmEntry, error) {
	var data struct{ DM []dmEntry }
	if err := c.get(ctx, "/channels", url.Values{"include-dm": {"true"}}, &data); err != nil {
		return nil, err
	}
	return data.DM, nil
}

// Reconstruct an inbox from current data, even if WebSocket delivery is off.
// The Bot role has no unread state, so never label a result unread.
func (c *client) recentInbox(ctx context.Context, in inboxInput) (any, error) {
	if in.Limit == 0 {
		in.Limit = 10
	}
	if in.Limit < 1 || in.Limit > 50 || in.DMOffset < 0 || in.DMOffset > 1<<30 {
		return nil, errors.New("limit must be 1-50 and dmOffset nonnegative")
	}
	if in.Until == "" {
		in.Until = time.Now().UTC().Format(time.RFC3339Nano)
	}
	q := url.Values{"limit": {strconv.Itoa(in.Limit)}, "to": {c.me}}
	if err := bounds(q, "after", "before", in.Since, in.Until); err != nil {
		return nil, err
	}
	if in.Since == "" {
		end, _ := time.Parse(time.RFC3339Nano, q.Get("before"))
		q.Set("after", end.Add(-24*time.Hour).Format(time.RFC3339Nano))
	}
	if in.IncludeGroups {
		var me struct{ Groups []string }
		if err := c.get(ctx, "/users/me", nil, &me); err != nil {
			return nil, err
		}
		for _, id := range me.Groups {
			q.Add("to", id)
		}
	}
	out := object{"since": q.Get("after"), "until": q.Get("before")}
	var mentions hits
	if err := c.get(ctx, "/messages", q, &mentions); err != nil {
		if !in.DMs {
			return nil, err
		}
		out["mentionsError"] = err.Error()
	} else {
		out["mentions"] = c.render(ctx, mentions.Items, 700)
		out["totalMentions"] = mentions.Total
	}
	if !in.DMs {
		return out, nil
	}
	dms, err := c.dmChannels(ctx)
	if err != nil {
		out["dmError"] = err.Error()
		return out, nil
	}
	start := min(len(dms), in.DMOffset)
	end := min(len(dms), start+10)
	if end < len(dms) {
		out["nextDMOffset"] = end
	}
	out["scannedDMChannels"] = end - start
	names := c.names(ctx)
	dmq := url.Values{"since": {q.Get("after")}, "until": {q.Get("before")}, "limit": {strconv.Itoa(in.Limit)}}
	conversations := make([]object, 0)
	for _, dm := range dms[start:end] {
		if !uuid.MatchString(dm.ID) {
			continue
		}
		var rows []message
		more, err := c.list(ctx, "/channels/"+dm.ID+"/messages", dmq, &rows)
		info := object{"channelId": dm.ID, "with": names[dm.UserID], "userId": dm.UserID}
		if err != nil {
			info["error"] = err.Error()
		} else {
			if len(rows) == 0 {
				continue
			}
			info["latestFromBot"] = rows[0].UserID == c.me
			info["hasOlderMessages"] = more
			info["items"] = c.render(ctx, rows, 400)
		}
		conversations = append(conversations, info)
	}
	out["dms"] = conversations
	return out, nil
}

type reactedInput struct {
	destination
	Window
	Stamp    string `json:"stamp,omitempty" jsonschema:"Filter to a stamp name or ID"`
	By       string `json:"by,omitempty" jsonschema:"Filter to reactions by @login or UUID"`
	MinUsers int    `json:"minUsers,omitempty" jsonschema:"At least this many distinct reacting users"`
	Rank     bool   `json:"rankByUsers,omitempty" jsonschema:"Sort this page by unique reactors, descending"`
}

func (c *client) reacted(ctx context.Context, in reactedInput) (any, error) {
	if in.MinUsers < 0 {
		return nil, errors.New("minUsers cannot be negative")
	}
	if in.Limit == 0 {
		in.Limit = 100
	}
	q, err := in.query()
	if err != nil {
		return nil, err
	}
	id, err := c.existingChannel(ctx, in.destination)
	if err != nil {
		return nil, err
	}
	var sid, uid string
	if in.Stamp != "" {
		sid, err = c.stampID(ctx, in.Stamp)
		if err != nil {
			return nil, err
		}
	}
	if in.By != "" {
		uid, err = c.userID(ctx, in.By)
		if err != nil {
			return nil, err
		}
	}
	var rows []message
	more, err := c.list(ctx, "/channels/"+id+"/messages", q, &rows)
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	presses := map[string]int{}
	found := make([]message, 0)
	for _, m := range rows {
		who := map[string]bool{}
		for _, r := range m.Stamps {
			if sid != "" && r.StampID != sid {
				continue
			}
			who[r.UserID] = true
			presses[m.ID] += r.Count
		}
		if len(who) < max(1, in.MinUsers) || (uid != "" && !who[uid]) {
			continue
		}
		count[m.ID] = len(who)
		found = append(found, m)
	}
	if in.Rank {
		slices.SortStableFunc(found, func(a, b message) int { return count[b.ID] - count[a.ID] })
	}
	items := make([]object, 0, len(found))
	for _, m := range c.render(ctx, found, 600) {
		items = append(items, object{"message": m, "reactors": count[m.ID], "presses": presses[m.ID]})
	}
	out := listResult(items, more, in.Offset+len(rows))
	out["scanned"] = len(rows)
	return out, nil
}
