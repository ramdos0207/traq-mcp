package main

import (
	"context"
	"crypto/rand"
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

// traQ's GET /users/{id}/dm-channel and GET /users/{id}/messages both
// create a channel on first access. Only an explicit upload can need this
// side effect. Reads, quote checks and previews use the existing DM index.
func (c *client) conversationID(ctx context.Context, path string, create bool) (string, error) {
	base := strings.TrimSuffix(path, "/messages")
	if id, ok := strings.CutPrefix(base, "/channels/"); ok && uuid.MatchString(id) {
		return id, nil
	}
	userID, ok := strings.CutPrefix(base, "/users/")
	if !ok || !uuid.MatchString(userID) {
		return "", errors.New("invalid DM target")
	}
	if !create {
		channels, err := c.dmChannels(ctx)
		if err != nil {
			return "", err
		}
		for _, ch := range channels {
			if ch.UserID == userID && uuid.MatchString(ch.ID) {
				return ch.ID, nil
			}
		}
		return "", errors.New("this Bot has no existing DM with that user")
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
		dest, err := c.conversationID(ctx, path, false)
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
	// Preserve the reviewed IDs even if a channel or group is renamed
	// between preview and send. Supply one nonce per draft, not per retry.
	if in.Nonce == "" {
		in.Nonce = rand.Text()
	}
	in.Mention = nil
	for _, entry := range d.mentions {
		ref := entry.ID
		if entry.Type == "group" {
			ref = "group:" + ref
		}
		in.Mention = append(in.Mention, ref)
	}
	if in.DM != "" {
		id := strings.TrimSuffix(strings.TrimPrefix(d.path, "/users/"), "/messages")
		in.DM = id
		var u user
		if err := c.get(ctx, "/users/"+id, nil, &u); err != nil {
			return nil, err
		}
		out["dmRecipient"] = u
	} else {
		id, err := c.conversationID(ctx, d.path, false)
		if err != nil {
			return nil, err
		}
		out["channelId"] = id
		in.Channel = id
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
	if strings.Contains(in.Content, "!{") {
		out["embedWarning"] = "Raw traQ markup in content may notify people even when embed is false. Check the raw content and IDs."
	}
	out["sendArguments"] = in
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

// A one-fragment edit keeps untouched embeds exactly as stored, including
// their original IDs. Never resolve mentions again during a correction.
type patchInput struct {
	messageRef
	OldText  string `json:"oldText" jsonschema:"A unique literal fragment from the current Markdown"`
	NewText  string `json:"newText" jsonschema:"Replacement Markdown with no automatic mention expansion"`
	Expected string `json:"expectedUpdatedAt,omitempty" jsonschema:"Required for apply; use timestamp from preview"`
	Apply    bool   `json:"apply,omitempty" jsonschema:"Defaults to a preview with no change"`
}

func (c *client) patchMessage(ctx context.Context, in patchInput) (any, error) {
	if in.OldText == "" || in.OldText == in.NewText {
		return nil, errors.New("provide a nonempty oldText and a different newText")
	}
	if in.Apply && in.Expected == "" {
		return nil, errors.New("preview first and pass expectedUpdatedAt")
	}
	m, err := c.one(ctx, in.Message)
	if err != nil {
		return nil, err
	}
	if m.UserID != c.me {
		return nil, errors.New("only the Bot's own messages can be edited")
	}
	if in.Expected != "" && in.Expected != m.UpdatedAt {
		return nil, errors.New("message changed; preview again")
	}
	start := strings.Index(m.Content, in.OldText)
	if start < 0 || start != strings.LastIndex(m.Content, in.OldText) {
		return nil, errors.New("oldText must match exactly once; use get_message with raw=true")
	}
	end := start + len(in.OldText)
	for _, loc := range embed.FindAllStringIndex(m.Content, -1) {
		if start < loc[1] && end > loc[0] {
			return nil, errors.New("cannot patch an embed; use edit_message with the full Markdown")
		}
	}
	body := compose{Content: m.Content[:start] + in.NewText + m.Content[end:]}
	if err := body.validate(); err != nil {
		return nil, err
	}
	for _, kind := range []string{"messages", "files"} {
		if !slices.Equal(c.links(m.Content, kind), c.links(body.Content, kind)) {
			return nil, errors.New("patch would change a quote or attachment; use edit_message")
		}
	}
	result := object{"url": c.origin + "/messages/" + m.ID, "applied": in.Apply}
	if !in.Apply {
		result["expectedUpdatedAt"] = m.UpdatedAt
		result["preview"] = c.readable(body.Content)
		return result, nil
	}
	if _, err := c.change(ctx, "PUT", "/messages/"+m.ID, nil, body); err != nil {
		return nil, err
	}
	return result, nil
}
