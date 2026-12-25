package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type compose struct {
	Content string `json:"content" jsonschema:"traQ Markdown, up to 10000 characters"`
	Embed   bool   `json:"embed,omitempty" jsonschema:"Resolve inline @mentions and #channels; may notify people. Defaults to false"`
	Nonce   string `json:"nonce,omitempty" jsonschema:"Unique deduplication key. Reuse for retries only"`
}

func (d compose) validate() error {
	if strings.TrimSpace(d.Content) == "" || utf8.RuneCountInString(d.Content) > 10000 {
		return errors.New("content must be 1-10000 characters")
	}
	if len(d.Nonce) > 128 {
		return errors.New("nonce too long")
	}
	return nil
}

type send struct {
	destination
	compose
	Cite        string   `json:"cite,omitempty" jsonschema:"Prepend a message permalink from the same conversation"`
	Attachments []string `json:"attachments,omitempty" jsonschema:"Up to five uploaded file IDs or links from this conversation"`
	Mention     []string `json:"mention,omitempty" jsonschema:"Prefix explicit mentions: @login or group:name. Leave embed false"`
}
type edit struct {
	messageRef
	compose
	ExpectedUpdatedAt string `json:"expectedUpdatedAt,omitempty" jsonschema:"Abort if the last update no longer matches this timestamp"`
}

// Resolve the user's DM to the actual channel only for operations requiring it.
func (c *client) conversationID(ctx context.Context, path string) (string, error) {
	base := strings.TrimSuffix(path, "/messages")
	if id, ok := strings.CutPrefix(base, "/channels/"); ok && uuid.MatchString(id) {
		return id, nil
	}
	var dm struct{ ID string }
	if err := c.get(ctx, base+"/dm-channel", nil, &dm); err != nil {
		return "", err
	}
	if !uuid.MatchString(dm.ID) {
		return "", errors.New("missing DM channel")
	}
	return dm.ID, nil
}

type entity struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Raw  string `json:"raw"`
}

func (c *client) mention(ctx context.Context, ref string) (entity, error) {
	if name, ok := strings.CutPrefix(ref, "group:"); ok {
		id, err := c.groupID(ctx, name)
		if err != nil {
			return entity{}, err
		}
		var g group
		if err := c.get(ctx, "/groups/"+id, nil, &g); err != nil {
			return entity{}, err
		}
		if !uuid.MatchString(name) && !strings.EqualFold(g.Name, strings.TrimPrefix(name, "@")) {
			return entity{}, errors.New("group renamed; refresh find_groups")
		}
		return entity{"group", id, "@" + g.Name}, nil
	}
	id, err := c.userID(ctx, ref)
	if err != nil {
		return entity{}, err
	}
	var u user
	if err := c.get(ctx, "/users/"+id, nil, &u); err != nil {
		return entity{}, err
	}
	return entity{"user", id, "@" + u.Name}, nil
}

type draft struct {
	path     string
	body     compose
	mentions []entity
}

func (c *client) prepare(ctx context.Context, in send) (draft, error) {
	var d draft
	if len(in.Attachments) > 5 || len(in.Mention) > 10 {
		return d, errors.New("at most 5 files and 10 mentions")
	}
	if in.Embed && len(in.Mention) > 0 {
		return d, errors.New("use explicit mention or embed, not both")
	}
	path, err := c.messagePath(ctx, in.destination)
	if err != nil {
		return d, err
	}
	d.path = path
	if len(in.Mention) > 0 {
		var names []string
		for _, ref := range in.Mention {
			e, err := c.mention(ctx, ref)
			if err != nil {
				return d, err
			}
			if slices.Contains(d.mentions, e) {
				continue
			}
			d.mentions = append(d.mentions, e)
			b, _ := json.Marshal(e)
			names = append(names, "!"+string(b))
		}
		in.Content = strings.Join(names, " ") + "\n" + in.Content
	}
	if in.Cite != "" || len(in.Attachments) > 0 {
		dest, err := c.conversationID(ctx, path)
		if err != nil {
			return d, err
		}
		if in.Cite != "" {
			m, err := c.one(ctx, in.Cite)
			if err != nil {
				return d, err
			}
			if m.ChannelID != dest {
				return d, errors.New("citation belongs to another conversation")
			}
			in.Content = c.origin + "/messages/" + m.ID + "\n" + in.Content
		}
		for _, ref := range in.Attachments {
			id, err := c.refID("files", ref)
			if err != nil {
				return d, err
			}
			var meta struct{ ChannelID string }
			if err := c.get(ctx, "/files/"+id+"/meta", nil, &meta); err != nil {
				return d, err
			}
			if meta.ChannelID != dest {
				return d, errors.New("attachment belongs to another conversation")
			}
			in.Content += "\n" + c.origin + "/files/" + id
		}
	}
	d.body = in.compose
	return d, d.body.validate()
}

func (c *client) preview(ctx context.Context, in send) (any, error) {
	d, err := c.prepare(ctx, in)
	if err != nil {
		return nil, err
	}
	out := object{"text": c.readable(d.body.Content), "characters": utf8.RuneCountInString(d.body.Content), "explicitMentions": d.mentions,
		"automaticEmbedding": d.body.Embed, "sent": false}
	if in.DM != "" {
		id := strings.TrimSuffix(strings.TrimPrefix(d.path, "/users/"), "/messages")
		var u user
		if err := c.get(ctx, "/users/"+id, nil, &u); err != nil {
			return nil, err
		}
		out["dmRecipient"] = u
	} else {
		id, err := c.conversationID(ctx, d.path)
		if err != nil {
			return nil, err
		}
		out["channelId"] = id
		if all, err := c.allChannels(ctx); err == nil {
			for _, ch := range all {
				if ch.ID == id {
					out["path"] = ch.Path
					out["forcedNotifications"] = ch.Forced
					out["archived"] = ch.Archived
				}
			}
		}
	}
	if in.Embed {
		out["warning"] = "traQ will resolve inline mentions at send time; recipients may be notified"
	}
	return out, nil
}

func (c *client) send(ctx context.Context, in send) (any, error) {
	d, err := c.prepare(ctx, in)
	if err != nil {
		return nil, err
	}
	data, err := c.change(ctx, "POST", d.path, nil, d.body)
	if err != nil {
		return nil, err
	}
	if out, ok := data.(object); ok {
		if id, ok := out["id"].(string); ok {
			out["url"] = c.origin + "/messages/" + id
		}
	}
	return data, nil
}

var embed = regexp.MustCompile(`!\{[^{}\n]{1,600}\}`)

func (c *client) readable(content string) string {
	return embed.ReplaceAllStringFunc(content, func(s string) string {
		var e entity
		if json.Unmarshal([]byte(s[1:]), &e) != nil || !uuid.MatchString(e.ID) {
			return s
		}
		switch e.Type {
		case "message", "file":
			return c.origin + "/" + e.Type + "s/" + e.ID
		case "channel", "user", "group":
			if e.Raw != "" {
				return e.Raw
			}
		}
		return s
	})
}

func (c *client) links(content string, kind string) []string {
	prefix := c.origin + "/" + kind + "/"
	out := []string{}
	for _, part := range strings.Split(c.readable(content), prefix)[1:] {
		if len(part) < 36 {
			continue
		}
		id := strings.ToLower(part[:36])
		if !uuid.MatchString(id) {
			continue
		}
		link := prefix + url.PathEscape(id)
		if !slices.Contains(out, link) {
			out = append(out, link)
		}
	}
	return out
}
