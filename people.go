package main

import (
	"context"
	"errors"
	"strings"
)

type groupRef struct {
	Group string `json:"group" jsonschema:"Exact group name or UUID"`
}
type patchProfile struct {
	DisplayName *string `json:"displayName,omitempty"`
	Bio         *string `json:"bio,omitempty"`
	Twitter     *string `json:"twitterId,omitempty"`
	Home        *string `json:"homeChannel,omitempty" jsonschema:"Channel path or UUID, empty to clear"`
}

func (t tools) peopleTools() {
	tool(t, "get_me", "Inspect the Bot's identity, traQ permissions, MCP access and WebSocket status. Optionally check membership in one channel.", read, func(ctx context.Context, in struct {
		Channel string `json:"channel,omitempty" jsonschema:"Check if this Bot has joined #path or channel UUID for events"`
	}) (any, error) {
		var me object
		if err := t.get(ctx, "/users/me", nil, &me); err != nil {
			return nil, err
		}
		if me == nil || me["bot"] != true || me["id"] != t.me {
			return nil, errors.New("Bot identity changed; restart traq-mcp")
		}
		conn := object{"readOnly": t.readOnly, "origin": t.origin, "version": version, "eventsEnabled": t.events != nil, "membershipConfigured": t.botID != ""}
		if t.events != nil {
			t.events.mu.Lock()
			conn["connected"] = t.events.connected
			conn["disconnects"] = t.events.disconnects
			conn["bufferedEvents"] = len(t.events.items)
			t.events.mu.Unlock()
		}
		if in.Channel != "" {
			id, err := t.channelID(ctx, in.Channel)
			if err != nil {
				return nil, err
			}
			var bots []struct{ BotUserID string }
			if err := t.get(ctx, "/channels/"+id+"/bots", nil, &bots); err != nil {
				return nil, err
			}
			joined := false
			for _, bot := range bots {
				if bot.BotUserID == t.me {
					joined = true
					break
				}
			}
			conn["membership"] = object{"channelId": id, "joined": joined}
		}
		me["mcp"] = conn
		return me, nil
	})
	tool(t, "get_user", "Read a user's profile, tags, stats, icon or Bot DM channel ID.", read, func(ctx context.Context, in struct {
		Page
		User    string `json:"user" jsonschema:"@login or UUID"`
		Section string `json:"section,omitempty" jsonschema:"profile, stats, tags, icon or dm-channel"`
	}) (any, error) {
		id, err := t.userID(ctx, in.User)
		if err != nil {
			return nil, err
		}
		path := "/users/" + id
		switch in.Section {
		case "", "profile":
		case "stats":
			return t.stats(ctx, path+"/stats", nil, in.Page)
		case "dm-channel":
			dm, err := t.conversationID(ctx, path+"/messages", false)
			if err != nil {
				return nil, err
			}
			return object{"id": dm, "userId": id}, nil
		case "tags":
			path += "/" + in.Section
		case "icon":
			return t.media(ctx, path+"/icon", "image")
		default:
			return nil, errors.New("invalid user section")
		}
		return t.fetch(ctx, path, nil)
	})
	tool(t, "update_profile", "Update only the specified fields of the Bot's profile.", modify, func(ctx context.Context, in patchProfile) (any, error) {
		if in.Home == nil && in.DisplayName == nil && in.Bio == nil && in.Twitter == nil {
			return nil, errors.New("specify at least one field")
		}
		if in.Home != nil {
			id := "00000000-0000-0000-0000-000000000000"
			if *in.Home != "" {
				v, err := t.channelID(ctx, *in.Home)
				if err != nil {
					return nil, err
				}
				id = v
			}
			in.Home = &id
		}
		result, err := t.change(ctx, "PATCH", "/users/me", nil, in)
		if err == nil {
			t.users.invalidate()
		}
		return result, err
	})
	tool(t, "get_tag", "Find users who have a given tag ID from get_user.", read, func(ctx context.Context, in struct {
		TagID string `json:"tagId"`
		Page
	}) (any, error) {
		if !uuid.MatchString(in.TagID) {
			return nil, errors.New("invalid tag UUID")
		}
		var tag struct {
			Tag   string
			Users []string
		}
		if err := t.get(ctx, "/tags/"+in.TagID, nil, &tag); err != nil {
			return nil, err
		}
		names := t.names(ctx)
		rows := make([]object, 0, len(tag.Users))
		for _, id := range tag.Users {
			rows = append(rows, object{"userId": id, "user": names[id]})
		}
		result, err := page(rows, in.Page)
		return object{"tag": tag.Tag, "users": result}, err
	})
	tool(t, "update_tag", "Add or remove a tag on an account. Lock or unlock only the Bot's own tags.", modify, func(ctx context.Context, in struct {
		User    string `json:"user,omitempty" jsonschema:"@login or UUID; omit for Bot"`
		Action  string `json:"action" jsonschema:"add, remove, lock or unlock"`
		Tag     string `json:"tag" jsonschema:"Tag text for add; tag UUID for other actions"`
		Confirm bool   `json:"confirm,omitempty" jsonschema:"Required when editing another user's tags"`
	}) (any, error) {
		path := "/users/me/tags"
		if in.User != "" {
			id, err := t.userID(ctx, in.User)
			if err != nil {
				return nil, err
			}
			if id != t.me {
				if err := confirm(in.Confirm); err != nil {
					return nil, err
				}
				if in.Action == "lock" || in.Action == "unlock" {
					return nil, errors.New("cannot lock another user's tags")
				}
				path = "/users/" + id + "/tags"
			}
		}
		if in.Action == "add" {
			return t.change(ctx, "POST", path, nil, object{"tag": in.Tag})
		}
		if !uuid.MatchString(in.Tag) {
			return nil, errors.New("use a tag UUID from the profile")
		}
		path += "/" + in.Tag
		switch in.Action {
		case "remove":
			return t.change(ctx, "DELETE", path, nil, nil)
		case "lock", "unlock":
			return t.change(ctx, "PATCH", path, nil, object{"isLocked": in.Action == "lock"})
		default:
			return nil, errors.New("invalid tag action")
		}
	})
	t.groupTools()
}

type groupFields struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Type        *string `json:"type,omitempty"`
}

func (t tools) groupTools() {
	tool(t, "get_group", "Read group details, admins and paginated member roles with login names.", read, func(ctx context.Context, in struct {
		groupRef
		Page
	}) (any, error) {
		id, err := t.groupID(ctx, in.Group)
		if err != nil {
			return nil, err
		}
		var g struct {
			ID, Name, Description, Type, Icon, CreatedAt, UpdatedAt string
			Members                                                 []struct{ ID, Role string }
			Admins                                                  []string
		}
		if err := t.get(ctx, "/groups/"+id, nil, &g); err != nil {
			return nil, err
		}
		users := t.names(ctx)
		members := make([]object, 0, len(g.Members))
		for _, m := range g.Members {
			members = append(members, object{"id": m.ID, "user": users[m.ID], "role": m.Role})
		}
		admins := make([]object, 0, len(g.Admins))
		for _, uid := range g.Admins {
			admins = append(admins, object{"id": uid, "user": users[uid]})
		}
		results, err := page(members, in.Page)
		if err != nil {
			return nil, err
		}
		return object{"id": id, "name": g.Name, "description": g.Description, "type": g.Type, "admins": admins, "members": results, "icon": g.Icon, "createdAt": g.CreatedAt, "updatedAt": g.UpdatedAt}, nil
	})
	change := func(ctx context.Context, method, path string, payload any) (any, error) {
		result, err := t.change(ctx, method, "/groups"+path, nil, payload)
		if err == nil {
			t.groups.invalidate()
		}
		return result, err
	}
	tool(t, "create_group", "Create a user group managed by this Bot.", add, func(ctx context.Context, in struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Type        string `json:"type,omitempty"`
	}) (any, error) {
		return change(ctx, "POST", "", in)
	})
	tool(t, "edit_group", "Edit the specified fields of a group administered by the Bot.", modify, func(ctx context.Context, in struct {
		groupRef
		groupFields
	}) (any, error) {
		if in.Name == nil && in.Type == nil && in.Description == nil {
			return nil, errors.New("specify fields to update")
		}
		id, err := t.groupID(ctx, in.Group)
		if err != nil {
			return nil, err
		}
		return change(ctx, "PATCH", "/"+id, in.groupFields)
	})
	tool(t, "delete_group", "Delete a Bot-managed group after explicit confirmation. Supply its UUID and exact current name.", modify, func(ctx context.Context, in struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Confirm bool   `json:"confirm"`
	}) (any, error) {
		if err := confirm(in.Confirm); err != nil {
			return nil, err
		}
		if !uuid.MatchString(in.ID) {
			return nil, errors.New("group UUID required")
		}
		var g group
		if err := t.get(ctx, "/groups/"+in.ID, nil, &g); err != nil {
			return nil, err
		}
		if g.Name != in.Name || in.Name == "" {
			return nil, errors.New("group name mismatch")
		}
		return change(ctx, "DELETE", "/"+in.ID, nil)
	})
	tool(t, "update_group_member", "Add or remove a group member, set a role, or change administrator access for one user.", modify, func(ctx context.Context, in struct {
		groupRef
		User    string  `json:"user" jsonschema:"@login or UUID"`
		Action  string  `json:"action" jsonschema:"add, remove, set_role, add_admin or remove_admin"`
		Role    *string `json:"role,omitempty" jsonschema:"Role for add or set_role"`
		Confirm bool    `json:"confirm,omitempty" jsonschema:"Required for removal or admin changes"`
	}) (any, error) {
		if strings.Contains(in.Action, "admin") || in.Action == "remove" {
			if err := confirm(in.Confirm); err != nil {
				return nil, err
			}
		}
		gid, err := t.groupID(ctx, in.Group)
		if err != nil {
			return nil, err
		}
		uid, err := t.userID(ctx, in.User)
		if err != nil {
			return nil, err
		}
		base := "/" + gid
		switch in.Action {
		case "add":
			payload := object{"id": uid}
			if in.Role != nil {
				payload["role"] = *in.Role
			}
			return change(ctx, "POST", base+"/members", payload)
		case "remove":
			return change(ctx, "DELETE", base+"/members/"+uid, nil)
		case "set_role":
			if in.Role == nil {
				return nil, errors.New("provide role")
			}
			return change(ctx, "PATCH", base+"/members/"+uid, object{"role": *in.Role})
		case "add_admin":
			return change(ctx, "POST", base+"/admins", object{"id": uid})
		case "remove_admin":
			return change(ctx, "DELETE", base+"/admins/"+uid, nil)
		default:
			return nil, errors.New("invalid action")
		}
	})
}
