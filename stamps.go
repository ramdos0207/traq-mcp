package main

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

type stampRef struct {
	Stamp string `json:"stamp" jsonschema:":stamp: name or UUID"`
}

func (t tools) reactionTools() {
	tool(t, "get_stamp", "Get stamp details, usage statistics or its actual image.", read, func(ctx context.Context, in struct {
		stampRef
		Section string `json:"section,omitempty" jsonschema:"info, stats or image"`
	}) (any, error) {
		id, err := t.stampID(ctx, in.Stamp)
		if err != nil {
			return nil, err
		}
		path := "/stamps/" + id
		switch in.Section {
		case "", "info":
			return t.fetch(ctx, path, nil)
		case "stats":
			return t.fetch(ctx, path+"/stats", nil)
		case "image":
			return t.media(ctx, path+"/image", "image")
		default:
			return nil, errors.New("invalid stamp section")
		}
	})
	tool(t, "my_stamps", "Bot's recently used or recommended stamps.", read, func(ctx context.Context, in struct {
		Limit       int  `json:"limit,omitempty"`
		Recommended bool `json:"recommended,omitempty"`
	}) (any, error) {
		n, err := (Page{Limit: in.Limit}).size()
		if err != nil {
			return nil, err
		}
		path := "/users/me/stamp-history"
		if in.Recommended {
			path = "/users/me/stamp-recommendations"
		}
		var rows []object
		if err := t.get(ctx, path, url.Values{"limit": {strconv.Itoa(n)}}, &rows); err != nil {
			return nil, err
		}
		all, _ := t.allStamps(ctx)
		for _, row := range rows {
			for _, s := range all {
				if row["stampId"] == s.ID {
					row["stamp"] = s.Name
					break
				}
			}
		}
		return rows, nil
	})
	tool(t, "list_reactions", "Inspect who reacted to a message, stamp names, counts and dates. Optionally filter by stamp.", read, func(ctx context.Context, in struct {
		Page
		messageRef
		Stamp string `json:"stamp,omitempty"`
	}) (any, error) {
		id, err := t.refID("messages", in.Message)
		if err != nil {
			return nil, err
		}
		var selected string
		if in.Stamp != "" {
			selected, err = t.stampID(ctx, in.Stamp)
			if err != nil {
				return nil, err
			}
		}
		var rows []reaction
		if err := t.get(ctx, "/messages/"+id+"/stamps", nil, &rows); err != nil {
			return nil, err
		}
		users := t.names(ctx)
		stamps, _ := t.allStamps(ctx)
		names := map[string]string{}
		for _, s := range stamps {
			names[s.ID] = s.Name
		}
		out := make([]object, 0, len(rows))
		for _, r := range rows {
			if selected == "" || r.StampID == selected {
				out = append(out, object{"user": users[r.UserID], "userId": r.UserID, "stamp": names[r.StampID], "stampId": r.StampID, "count": r.Count, "createdAt": r.CreatedAt, "updatedAt": r.UpdatedAt})
			}
		}
		return page(out, in.Page)
	})
	tool(t, "add_reaction", "Add one or more copies of a traQ stamp as the Bot. Repeated calls accumulate.", add, func(ctx context.Context, in struct {
		messageRef
		stampRef
		Count int `json:"count,omitempty" jsonschema:"1-100, default 1"`
	}) (any, error) {
		if in.Count == 0 {
			in.Count = 1
		}
		if in.Count < 1 || in.Count > 100 {
			return nil, errors.New("count must be 1-100")
		}
		id, err := t.refID("messages", in.Message)
		if err != nil {
			return nil, err
		}
		sid, err := t.stampID(ctx, in.Stamp)
		if err != nil {
			return nil, err
		}
		return t.change(ctx, "POST", "/messages/"+id+"/stamps/"+sid, nil, object{"count": in.Count})
	})
	tool(t, "remove_reaction", "Remove the Bot's reaction. Only on its own posts can the Bot remove named users' reactions with confirmation.", modify, func(ctx context.Context, in struct {
		messageRef
		stampRef
		Users   []string `json:"users,omitempty" jsonschema:"Omit for self"`
		Confirm bool     `json:"confirm,omitempty"`
	}) (any, error) {
		id, err := t.refID("messages", in.Message)
		if err != nil {
			return nil, err
		}
		sid, err := t.stampID(ctx, in.Stamp)
		if err != nil {
			return nil, err
		}
		q := url.Values{}
		if len(in.Users) > 0 {
			if err := confirm(in.Confirm); err != nil {
				return nil, err
			}
			ids, err := t.userIDs(ctx, in.Users)
			if err != nil {
				return nil, err
			}
			q["userIds"] = ids
		}
		return t.change(ctx, "DELETE", "/messages/"+id+"/stamps/"+sid, q, nil)
	})
}
