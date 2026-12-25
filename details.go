package main

import (
	"context"
	"net/url"
	"strings"
)

// The upstream stats arrays can contain thousands of IDs. Return a page of
// named rows from each ranking and retain the counts for interpretation.
func (c *client) stats(ctx context.Context, path string, q url.Values, p Page) (any, error) {
	var data struct {
		Total  int      `json:"totalMessageCount"`
		Date   string   `json:"datetime"`
		Stamps []object `json:"stamps"`
		Users  []object `json:"users"`
	}
	if err := c.get(ctx, path, q, &data); err != nil {
		return nil, err
	}
	if _, err := p.size(); err != nil {
		return nil, err
	}
	stampRows := data.Stamps
	names := map[string]string{}
	if len(stampRows) > 0 {
		stamps, _ := c.allStamps(ctx)
		for _, s := range stamps {
			names[s.ID] = s.Name
		}
		for _, v := range stampRows {
			if id, ok := v["id"].(string); ok {
				v["stamp"] = names[id]
			}
		}
	}
	stamps, _ := page(stampRows, p)
	out := object{"totalMessageCount": data.Total, "datetime": data.Date, "stamps": stamps}
	if data.Users != nil {
		users := c.names(ctx)
		for _, v := range data.Users {
			if id, ok := v["id"].(string); ok {
				v["user"] = users[id]
			}
		}
		out["users"], _ = page(data.Users, p)
	}
	return out, nil
}

func (c *client) channelDetails(ctx context.Context, id string, p Page) (any, error) {
	var data object
	if err := c.get(ctx, "/channels/"+id, nil, &data); err != nil {
		return nil, err
	}
	if all, err := c.allChannels(ctx); err == nil {
		rows := make([]object, 0)
		for _, ch := range all {
			if ch.ID == id {
				data["path"] = ch.Path
				data["url"] = c.origin + "/channels/" + strings.TrimPrefix(ch.Path, "#")
			}
			if ch.Parent == id {
				rows = append(rows, object{"id": ch.ID, "path": ch.Path, "archived": ch.Archived})
			}
		}
		children, err := page(rows, p)
		if err != nil {
			return nil, err
		}
		data["children"] = children
	}
	return data, nil
}

func (c *client) channelPeople(ctx context.Context, path, kind string, p Page) (any, error) {
	users := c.names(ctx)
	if kind == "subscribers" {
		var ids []string
		if err := c.get(ctx, path, nil, &ids); err != nil {
			return nil, err
		}
		entries := make([]object, 0, len(ids))
		for _, id := range ids {
			entries = append(entries, object{"id": id, "user": users[id]})
		}
		return page(entries, p)
	}
	var entries []object
	if err := c.get(ctx, path, nil, &entries); err != nil {
		return nil, err
	}
	for _, v := range entries {
		key := "userId"
		if kind == "bots" {
			key = "botUserId"
		}
		if id, ok := v[key].(string); ok {
			v["user"] = users[id]
			v["isSelf"] = id == c.me
		}
	}
	return page(entries, p)
}

type roomsInput struct {
	Page
	Channel string `json:"channel,omitempty" jsonschema:"Filter by channel path or UUID"`
	User    string `json:"user,omitempty" jsonschema:"Filter by participant @login or UUID"`
}

func (c *client) rooms(ctx context.Context, in roomsInput) (any, error) {
	var channelID, userID string
	var err error
	if in.Channel != "" {
		channelID, err = c.channelID(ctx, in.Channel)
		if err != nil {
			return nil, err
		}
	}
	if in.User != "" {
		userID, err = c.userID(ctx, in.User)
		if err != nil {
			return nil, err
		}
	}
	var rooms []struct {
		ID           string `json:"roomId"`
		Metadata     string
		IsWebinar    bool
		Participants []struct {
			Identity, JoinedAt, Name string
			CanPublish               bool
		}
	}
	if err := c.get(ctx, "/qall/rooms", nil, &rooms); err != nil {
		return nil, err
	}
	out := make([]object, 0)
	if len(rooms) == 0 {
		return page(out, in.Page)
	}
	paths := map[string]string{}
	channels, _ := c.allChannels(ctx)
	for _, ch := range channels {
		paths[ch.ID] = ch.Path
	}
	users := c.names(ctx)
	for _, r := range rooms {
		if channelID != "" && r.ID != channelID {
			continue
		}
		include := userID == ""
		participants := make([]object, 0, len(r.Participants))
		for _, part := range r.Participants {
			uid, _, _ := strings.Cut(part.Identity, "_")
			if uid == userID {
				include = true
			}
			participants = append(participants, object{"user": users[uid], "name": part.Name, "joinedAt": part.JoinedAt, "canPublish": part.CanPublish})
		}
		if include {
			out = append(out, object{"roomId": r.ID, "channel": paths[r.ID], "isWebinar": r.IsWebinar, "metadata": r.Metadata, "participants": participants})
		}
	}
	return page(out, in.Page)
}
