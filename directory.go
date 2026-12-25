package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Only reference data is cached. Published snapshots are immutable.
type cache[T any] struct {
	mu    sync.Mutex
	until time.Time
	items []T
}

func (d *cache[T]) load(ctx context.Context, fetch func(context.Context) ([]T, error)) ([]T, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Now().Before(d.until) {
		return d.items, nil
	}
	data, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	d.items = data
	d.until = time.Now().Add(3 * time.Minute)
	return data, nil
}
func (d *cache[T]) invalidate() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.until = time.Time{}
}

type user struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Display string `json:"displayName"`
	Bot     bool   `json:"bot,omitempty"`
	State   int    `json:"state"`
}
type channel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Parent   string `json:"parentId,omitempty"`
	Path     string `json:"path"`
	Topic    string `json:"topic,omitempty"`
	Archived bool   `json:"archived,omitempty"`
	Forced   bool   `json:"force,omitempty"`
}
type stamp struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Unicode bool   `json:"isUnicode,omitempty"`
	Creator string `json:"creatorId,omitempty"`
}
type group struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Description string                `json:"description,omitempty"`
	Type        string                `json:"type,omitempty"`
	Members     []struct{ ID string } `json:"-"`
	Count       int                   `json:"memberCount"`
}

func (c *client) allChannels(ctx context.Context) ([]channel, error) {
	return c.channels.load(ctx, func(ctx context.Context) ([]channel, error) {
		var data struct{ Public []channel }
		if err := c.get(ctx, "/channels", nil, &data); err != nil {
			return nil, err
		}
		index := make(map[string]channel, len(data.Public))
		for _, ch := range data.Public {
			index[ch.ID] = ch
		}
		for i, ch := range data.Public {
			path := ch.Name
			for depth := 0; ch.Parent != ""; depth++ {
				if depth > 64 {
					return nil, errors.New("invalid traQ channel tree")
				}
				parent, ok := index[ch.Parent]
				if !ok {
					break
				}
				path = parent.Name + "/" + path
				ch = parent
			}
			data.Public[i].Path = "#" + path
		}
		slices.SortFunc(data.Public, func(a, b channel) int { return strings.Compare(a.Path, b.Path) })
		return data.Public, nil
	})
}

func (c *client) allUsers(ctx context.Context) ([]user, error) {
	return c.users.load(ctx, func(ctx context.Context) ([]user, error) {
		var rows []user
		err := c.get(ctx, "/users", url.Values{"include-suspended": {"true"}}, &rows)
		slices.SortFunc(rows, func(a, b user) int { return strings.Compare(a.Name, b.Name) })
		return rows, err
	})
}
func (c *client) allStamps(ctx context.Context) ([]stamp, error) {
	return c.stamps.load(ctx, func(ctx context.Context) ([]stamp, error) {
		var rows []stamp
		err := c.get(ctx, "/stamps", url.Values{"include-unicode": {"true"}}, &rows)
		slices.SortFunc(rows, func(a, b stamp) int { return strings.Compare(a.Name, b.Name) })
		return rows, err
	})
}
func (c *client) allGroups(ctx context.Context) ([]group, error) {
	return c.groups.load(ctx, func(ctx context.Context) ([]group, error) {
		var rows []struct {
			group
			Members []struct{ ID string } `json:"members"`
		}
		if err := c.get(ctx, "/groups", nil, &rows); err != nil {
			return nil, err
		}
		out := make([]group, len(rows))
		for i, r := range rows {
			out[i] = r.group
			out[i].Count = len(r.Members)
			out[i].Members = r.Members
		}
		slices.SortFunc(out, func(a, b group) int { return strings.Compare(a.Name, b.Name) })
		return out, nil
	})
}

// Resolve destinations afresh and never accept a fuzzy name match for a write.
func (c *client) channelID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if uuid.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	path := strings.TrimPrefix(ref, c.origin+"/channels/")
	path = strings.Trim(strings.TrimPrefix(path, "#"), "/")
	if path == "" || strings.ContainsAny(path, "?#:") {
		return "", errors.New("expected #parent/channel or channel UUID")
	}
	var data struct{ Public []channel }
	if err := c.get(ctx, "/channels", url.Values{"path": {path}}, &data); err != nil {
		return "", err
	}
	if len(data.Public) != 1 || !uuid.MatchString(data.Public[0].ID) {
		return "", errors.New("channel not found; try find_channels")
	}
	return data.Public[0].ID, nil
}

func (c *client) userID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if uuid.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	name := strings.TrimPrefix(strings.TrimPrefix(ref, c.origin+"/users/"), "@")
	if name == "" {
		return "", errors.New("expected @user or UUID")
	}
	var rows []user
	if err := c.get(ctx, "/users", url.Values{"name": {name}}, &rows); err != nil {
		return "", err
	}
	if len(rows) == 1 && strings.EqualFold(rows[0].Name, name) && uuid.MatchString(rows[0].ID) {
		return rows[0].ID, nil
	}
	return "", errors.New("unknown login; use find_users and an exact @name or UUID")
}

func (c *client) groupID(ctx context.Context, ref string) (string, error) {
	if uuid.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	groups, err := c.allGroups(ctx)
	if err != nil {
		return "", err
	}
	var id string
	for _, g := range groups {
		if strings.EqualFold(g.Name, strings.TrimPrefix(ref, "@")) {
			if id != "" {
				return "", errors.New("ambiguous group; specify UUID")
			}
			id = g.ID
		}
	}
	if !uuid.MatchString(id) {
		return "", errors.New("unknown group; try find_groups")
	}
	return id, nil
}

func (c *client) stampID(ctx context.Context, ref string) (string, error) {
	if uuid.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	stamps, err := c.allStamps(ctx)
	if err != nil {
		return "", err
	}
	name := strings.Trim(ref, ":")
	for _, s := range stamps {
		if s.Name == name && uuid.MatchString(s.ID) {
			return s.ID, nil
		}
	}
	return "", errors.New("unknown stamp; try find_stamps")
}

type find struct {
	Page
	Query   string `json:"query,omitempty" jsonschema:"Case-insensitive substring; omit to browse"`
	Refresh bool   `json:"refresh,omitempty" jsonschema:"Refresh the three-minute catalog"`
}
type findChannels struct {
	find
	Parent   string `json:"parent,omitempty" jsonschema:"Direct children of #path or ID; / for root channels"`
	Archived bool   `json:"includeArchived,omitempty"`
}
type findUsers struct {
	find
	Bot       *bool `json:"bot,omitempty"`
	Suspended bool  `json:"includeSuspended,omitempty"`
	Online    bool  `json:"onlineOnly,omitempty"`
}
type findStamps struct {
	find
	Unicode *bool  `json:"unicode,omitempty"`
	Creator string `json:"creator,omitempty" jsonschema:"@user or UUID"`
}
type findGroups struct {
	find
	Member string `json:"member,omitempty" jsonschema:"@user or UUID"`
	Type   string `json:"type,omitempty"`
}

// Keep the catalog's deterministic order within matches of the same rank.
// An exact :name: or @login should never be pushed off the first page.
func ranked[T any](items []T, query string, label func(T) string, p Page) (any, error) {
	if query == "" {
		return page(items, p)
	}
	key := strings.ToLower(query)
	var buckets [4][]T
	for _, item := range items {
		name := strings.ToLower(label(item))
		rank := 3
		switch {
		case name == key:
			rank = 0
		case strings.HasPrefix(name, key):
			rank = 1
		case strings.Contains(name, key):
			rank = 2
		}
		buckets[rank] = append(buckets[rank], item)
	}
	ordered := make([]T, 0, len(items))
	for _, bucket := range buckets {
		ordered = append(ordered, bucket...)
	}
	return page(ordered, p)
}

func (t tools) directoryTools() {
	tool(t, "find_channels", "Browse public channels by full path, topic or parent. Returns #paths and IDs.", read, func(ctx context.Context, in findChannels) (any, error) {
		if in.Refresh {
			t.channels.invalidate()
		}
		var parent string
		if in.Parent != "" && in.Parent != "/" {
			id, err := t.channelID(ctx, in.Parent)
			if err != nil {
				return nil, err
			}
			parent = id
		}
		rows, err := t.allChannels(ctx)
		if err != nil {
			return nil, err
		}
		parts := make([]channel, 0)
		for _, r := range rows {
			if (!in.Archived && r.Archived) || (in.Parent != "" && r.Parent != parent) {
				continue
			}
			if matches(in.Query, r.Path) || matches(in.Query, r.Topic) {
				r.Topic = crop(r.Topic, 140)
				parts = append(parts, r)
			}
		}
		return ranked(parts, strings.TrimPrefix(in.Query, "#"), func(ch channel) string { return strings.TrimPrefix(ch.Path, "#") }, in.Page)
	})
	tool(t, "find_users", "Find accounts by login or display name, optionally filter to online users, humans or bots.", read, func(ctx context.Context, in findUsers) (any, error) {
		if in.Refresh {
			t.users.invalidate()
		}
		var online []string
		if in.Online {
			if err := t.get(ctx, "/activity/onlines", nil, &online); err != nil {
				return nil, err
			}
		}
		rows, err := t.allUsers(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]user, 0)
		for _, r := range rows {
			if (!in.Suspended && r.State != 1) || (in.Bot != nil && r.Bot != *in.Bot) || (in.Online && !slices.Contains(online, r.ID)) {
				continue
			}
			if matches(strings.TrimPrefix(in.Query, "@"), r.Name) || matches(in.Query, r.Display) {
				out = append(out, r)
			}
		}
		return ranked(out, strings.TrimPrefix(in.Query, "@"), func(u user) string { return u.Name }, in.Page)
	})
	tool(t, "find_stamps", "Search original and Unicode stamps by name or creator.", read, func(ctx context.Context, in findStamps) (any, error) {
		if in.Refresh {
			t.stamps.invalidate()
		}
		var creator string
		if in.Creator != "" {
			id, err := t.userID(ctx, in.Creator)
			if err != nil {
				return nil, err
			}
			creator = id
		}
		rows, err := t.allStamps(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]stamp, 0)
		for _, r := range rows {
			if (in.Unicode != nil && r.Unicode != *in.Unicode) || (creator != "" && r.Creator != creator) {
				continue
			}
			if matches(strings.Trim(in.Query, ":"), r.Name) {
				out = append(out, r)
			}
		}
		return ranked(out, strings.Trim(in.Query, ":"), func(s stamp) string { return s.Name }, in.Page)
	})
	tool(t, "find_groups", "Find user groups by name, description, type or member.", read, func(ctx context.Context, in findGroups) (any, error) {
		if in.Refresh {
			t.groups.invalidate()
		}
		var member string
		if in.Member != "" {
			id, err := t.userID(ctx, in.Member)
			if err != nil {
				return nil, err
			}
			member = id
		}
		rows, err := t.allGroups(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]group, 0)
		for _, g := range rows {
			if in.Type != "" && g.Type != in.Type {
				continue
			}
			if member != "" && !slices.Contains(g.Members, struct{ ID string }{member}) {
				continue
			}
			if matches(strings.TrimPrefix(in.Query, "@"), g.Name) || matches(in.Query, g.Description) {
				out = append(out, g)
			}
		}
		return ranked(out, strings.TrimPrefix(in.Query, "@"), func(g group) string { return g.Name }, in.Page)
	})
}

func (c *client) userIDs(ctx context.Context, refs []string) ([]string, error) {
	if len(refs) > 20 {
		return nil, fmt.Errorf("maximum 20 users")
	}
	ids := make([]string, 0, len(refs))
	for _, v := range refs {
		id, err := c.userID(ctx, v)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
