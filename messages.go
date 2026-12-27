package main

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type message struct {
	ID        string     `json:"id"`
	UserID    string     `json:"userId"`
	ChannelID string     `json:"channelId"`
	Content   string     `json:"content"`
	CreatedAt string     `json:"createdAt"`
	UpdatedAt string     `json:"updatedAt"`
	Pinned    bool       `json:"pinned"`
	Stamps    []reaction `json:"stamps"`
}
type reaction struct {
	UserID    string `json:"userId"`
	StampID   string `json:"stampId"`
	Count     int    `json:"count"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}
type rendered struct {
	ID        string         `json:"id"`
	URL       string         `json:"url"`
	Author    string         `json:"author"`
	Channel   string         `json:"channel"`
	CreatedAt string         `json:"createdAt"`
	EditedAt  string         `json:"editedAt,omitempty"`
	Text      string         `json:"text"`
	Truncated bool           `json:"truncated,omitempty"`
	Pinned    bool           `json:"pinned,omitempty"`
	Reactions map[string]int `json:"reactions,omitempty"`
}

// Catalog failures should never hide a successfully retrieved conversation.
// Fall back to UUIDs if enrichment isn't available.
func (c *client) render(ctx context.Context, messages []message, length int) []rendered {
	out := make([]rendered, 0, len(messages))
	if len(messages) == 0 {
		return out
	}
	users := map[string]string{}
	channels := map[string]string{}
	stamps := map[string]string{}
	for _, m := range messages {
		users[m.UserID] = m.UserID
		channels[m.ChannelID] = m.ChannelID
		for _, r := range m.Stamps {
			stamps[r.StampID] = r.StampID
		}
	}
	if list, err := c.allUsers(ctx); err == nil {
		for _, u := range list {
			if _, ok := users[u.ID]; ok {
				users[u.ID] = "@" + u.Name
			}
		}
	}
	if list, err := c.allChannels(ctx); err == nil {
		for _, ch := range list {
			if _, ok := channels[ch.ID]; ok {
				channels[ch.ID] = ch.Path
			}
		}
	}
	if len(stamps) > 0 {
		if list, err := c.allStamps(ctx); err == nil {
			for _, s := range list {
				if _, ok := stamps[s.ID]; ok {
					stamps[s.ID] = ":" + s.Name + ":"
				}
			}
		}
	}
	for _, m := range messages {
		text := c.readable(m.Content)
		item := rendered{ID: m.ID, URL: c.origin + "/messages/" + m.ID, Author: users[m.UserID], Channel: channels[m.ChannelID],
			CreatedAt: m.CreatedAt, Text: crop(text, length), Truncated: utf8.RuneCountInString(text) > length, Pinned: m.Pinned}
		if m.UpdatedAt != m.CreatedAt {
			item.EditedAt = m.UpdatedAt
		}
		if len(m.Stamps) > 0 {
			item.Reactions = map[string]int{}
			for _, r := range m.Stamps {
				item.Reactions[stamps[r.StampID]] += r.Count
			}
		}
		out = append(out, item)
	}
	return out
}

type messageRef struct {
	Message string `json:"message" jsonschema:"Message URL or UUID"`
}
type getMessage struct {
	messageRef
	Raw   bool `json:"raw,omitempty" jsonschema:"Include original Markdown, IDs, and individual stamp records"`
	Files bool `json:"includeFileInfo,omitempty" jsonschema:"Resolve metadata for the first five linked files without downloading their contents"`
}
type contextInput struct {
	messageRef
	Before *int `json:"before,omitempty" jsonschema:"Preceding messages 0-40 (default 8)"`
	After  *int `json:"after,omitempty" jsonschema:"Following messages 0-40 (default 8)"`
}

func (c *client) one(ctx context.Context, ref string) (message, error) {
	var m message
	id, err := c.refID("messages", ref)
	if err != nil {
		return m, err
	}
	err = c.get(ctx, "/messages/"+id, nil, &m)
	return m, err
}

func (c *client) context(ctx context.Context, in contextInput) (any, error) {
	m, err := c.one(ctx, in.Message)
	if err != nil {
		return nil, err
	}
	if !uuid.MatchString(m.ChannelID) {
		return nil, errors.New("missing channel ID")
	}
	around := func(n *int, order, bound string) ([]message, bool, error) {
		limit := 8
		if n != nil {
			limit = *n
		}
		if limit < 0 || limit > 40 {
			return nil, false, errors.New("context sizes must be 0-40")
		}
		if limit == 0 {
			return nil, false, nil
		}
		var items []message
		q := url.Values{"order": {order}, bound: {m.CreatedAt}, "limit": {strconv.Itoa(limit)}}
		more, err := c.list(ctx, "/channels/"+m.ChannelID+"/messages", q, &items)
		return items, more, err
	}
	before, older, err := around(in.Before, "desc", "until")
	if err != nil {
		return nil, err
	}
	after, newer, err := around(in.After, "asc", "since")
	if err != nil {
		return nil, err
	}
	slices.Reverse(before)
	items := append(append(before, m), after...)
	return object{"target": m.ID, "items": c.render(ctx, items, 1200), "moreBefore": older, "moreAfter": newer}, nil
}

type destination struct {
	Channel string `json:"channel,omitempty" jsonschema:"Exact #parent/channel path or UUID. Omit for DM"`
	DM      string `json:"dm,omitempty" jsonschema:"DM with @login or user UUID. Omit for channel"`
}

func (c *client) messagePath(ctx context.Context, d destination) (string, error) {
	if (d.Channel == "") == (d.DM == "") {
		return "", errors.New("specify exactly one of channel or dm")
	}
	if d.Channel != "" {
		id, err := c.channelID(ctx, d.Channel)
		if err != nil {
			return "", err
		}
		return "/channels/" + id + "/messages", nil
	}
	id, err := c.userID(ctx, d.DM)
	if err != nil {
		return "", err
	}
	return "/users/" + id + "/messages", nil
}

type history struct {
	destination
	Window
	MaxChars int `json:"maxChars,omitempty" jsonschema:"Characters per post (default 1200, max 10000). Use a smaller page for full text."`
}

func (c *client) existingChannel(ctx context.Context, d destination) (string, error) {
	path, err := c.messagePath(ctx, d)
	if err != nil {
		return "", err
	}
	return c.conversationID(ctx, path, false)
}

func (c *client) history(ctx context.Context, in history) (any, error) {
	if in.Until == "" {
		in.Until = time.Now().UTC().Format(time.RFC3339Nano)
	}
	q, err := in.query()
	if err != nil {
		return nil, err
	}
	id, err := c.existingChannel(ctx, in.destination)
	if err != nil {
		return nil, err
	}
	if in.MaxChars == 0 {
		in.MaxChars = 1200
	}
	if in.MaxChars < 1 || in.MaxChars > 10000 {
		return nil, errors.New("maxChars must be 1-10000")
	}
	var rows []message
	more, err := c.list(ctx, "/channels/"+id+"/messages", q, &rows)
	if err != nil {
		return nil, err
	}
	result := listResult(c.render(ctx, rows, in.MaxChars), more, in.Offset+len(rows))
	result["channelId"] = id
	result["since"] = q.Get("since")
	result["until"] = q.Get("until")
	return result, nil
}

type searchInput struct {
	searchFilters
	To []string `json:"to,omitempty" jsonschema:"Explicit mention targets as @login, UUID or group:name. Use search_mentions to include a user's groups."`
}

type mentionSearchInput struct {
	searchFilters
	User string `json:"user" jsonschema:"Exact @login or user UUID"`
}

type searchFilters struct {
	Page
	Word           string   `json:"word,omitempty" jsonschema:"Full text query; use double quotes for a phrase"`
	Channel        string   `json:"channel,omitempty" jsonschema:"Exact #path or channel UUID"`
	DM             string   `json:"dm,omitempty" jsonschema:"Search the Bot's DM with @login instead of public channels"`
	From           []string `json:"from,omitempty" jsonschema:"Authors as @login, UUID or group:name"`
	Citation       string   `json:"citation,omitempty" jsonschema:"Find posts quoting this message URL or UUID"`
	After          string   `json:"after,omitempty" jsonschema:"RFC3339 or YYYY-MM-DD (midnight JST)"`
	Before         string   `json:"before,omitempty" jsonschema:"RFC3339 or YYYY-MM-DD (midnight JST)"`
	Bot            *bool    `json:"bot,omitempty"`
	HasURL         *bool    `json:"hasURL,omitempty"`
	HasAttachments *bool    `json:"hasAttachments,omitempty"`
	HasImage       *bool    `json:"hasImage,omitempty"`
	HasVideo       *bool    `json:"hasVideo,omitempty"`
	HasAudio       *bool    `json:"hasAudio,omitempty"`
	Sort           string   `json:"sort,omitempty" jsonschema:"createdAt (newest first), updatedAt, -createdAt or -updatedAt (oldest first)"`
}

type hits struct {
	Total int       `json:"totalHits"`
	Items []message `json:"hits"`
}

func (c *client) searchQuery(ctx context.Context, in searchFilters, to []string) (url.Values, error) {
	n, err := in.size()
	if err != nil {
		return nil, err
	}
	if n+in.Offset > 10000 {
		return nil, errors.New("limit plus offset exceeds 10000; narrow the date range")
	}
	q := url.Values{"limit": {strconv.Itoa(n)}, "offset": {strconv.Itoa(in.Offset)}}
	if err := bounds(q, "after", "before", in.After, in.Before); err != nil {
		return nil, err
	}
	if in.Word != "" {
		q.Set("word", in.Word)
	}
	if in.Sort != "" {
		if !slices.Contains([]string{"createdAt", "updatedAt", "-createdAt", "-updatedAt"}, in.Sort) {
			return nil, errors.New("invalid sort")
		}
		q.Set("sort", in.Sort)
	}
	if in.DM != "" || in.Channel != "" {
		id, err := c.existingChannel(ctx, destination{DM: in.DM, Channel: in.Channel})
		if err != nil {
			return nil, err
		}
		q.Set("in", id)
	}
	if in.Citation != "" {
		id, err := c.refID("messages", in.Citation)
		if err != nil {
			return nil, err
		}
		q.Set("citation", id)
	}
	for key, refs := range map[string][]string{"from": in.From, "to": to} {
		if len(refs) > 10 {
			return nil, errors.New("maximum 10 names per filter")
		}
		for _, ref := range refs {
			var id string
			if group, ok := strings.CutPrefix(ref, "group:"); ok {
				id, err = c.groupID(ctx, group)
			} else {
				id, err = c.userID(ctx, ref)
			}
			if err != nil {
				return nil, err
			}
			q.Add(key, id)
		}
	}
	for k, v := range map[string]*bool{"bot": in.Bot, "hasURL": in.HasURL, "hasAttachments": in.HasAttachments, "hasImage": in.HasImage, "hasVideo": in.HasVideo, "hasAudio": in.HasAudio} {
		if v != nil {
			q.Set(k, strconv.FormatBool(*v))
		}
	}
	return q, nil
}

func (c *client) search(ctx context.Context, in searchInput) (any, error) {
	q, err := c.searchQuery(ctx, in.searchFilters, in.To)
	if err != nil {
		return nil, err
	}
	return c.searchResults(ctx, q, in.Offset)
}

func (c *client) searchMentions(ctx context.Context, in mentionSearchInput) (any, error) {
	q, err := c.searchQuery(ctx, in.searchFilters, nil)
	if err != nil {
		return nil, err
	}
	id, err := c.userID(ctx, in.User)
	if err != nil {
		return nil, err
	}
	var profile struct{ Groups []string }
	if err := c.get(ctx, "/users/"+id, nil, &profile); err != nil {
		return nil, err
	}
	// traQ ORs repeated "to" values. Keep all memberships in a single query
	// so a post mentioning multiple targets counts only once across pages.
	q["to"] = append([]string{id}, profile.Groups...)
	return c.searchResults(ctx, q, in.Offset)
}

func (c *client) searchResults(ctx context.Context, q url.Values, offset int) (object, error) {
	var result hits
	if err := c.get(ctx, "/messages", q, &result); err != nil {
		return nil, err
	}
	next := offset + len(result.Items)
	out := listResult(c.render(ctx, result.Items, 1000), next < min(10000, result.Total) && len(result.Items) > 0, next)
	out["totalHits"] = result.Total
	return out, nil
}

func (t tools) messageTools() {
	tool(t, "search_messages", "Full-text search public messages or a specific Bot DM. Use citation for replies and get_message for full text. Time filters include relative dates like -7d.", read, t.search)
	tool(t, "search_mentions", "Find direct mentions of a user and mentions of any of their current groups, even before they joined. Searches public messages or a specified Bot DM. No default time limit. Use nextOffset to page.", read, t.searchMentions)
	tool(t, "list_messages", "Read a channel or an existing Bot DM. Newest first. For stable pagination reuse the returned since and until with nextOffset as offset.", read, t.history)
	tool(t, "get_message", "Read a full message by ID or link. Set raw for unmodified Markdown before editing.", read, func(ctx context.Context, in getMessage) (any, error) {
		m, err := t.one(ctx, in.Message)
		if err != nil {
			return nil, err
		}
		result := object{"message": t.render(ctx, []message{m}, 10000)[0], "authoredByBot": m.UserID == t.me, "updatedAt": m.UpdatedAt}
		files := t.links(m.Content, "files")
		result["files"] = files
		if in.Files {
			metadata := make([]object, 0, min(5, len(files)))
			for _, link := range files[:min(5, len(files))] {
				id, err := t.refID("files", link)
				if err != nil {
					return nil, err
				}
				meta, err := t.fileInfo(ctx, id)
				if err != nil {
					meta = object{"url": link, "error": err.Error()}
				}
				metadata = append(metadata, meta)
			}
			result["fileInfo"] = metadata
			result["moreFiles"] = len(files) > len(metadata)
		}
		result["quotes"] = t.links(m.Content, "messages")
		if in.Raw {
			result["raw"] = m
		}
		return result, nil
	})
	tool(t, "message_context", "Read a message and the conversation immediately before and after it, in chronological order.", read, t.context)
	tool(t, "preview_message", "Check recipients, attachments and quotes without posting. After user approval, sendArguments can be passed to send_message with resolved IDs and a unique retry nonce.", read, t.preview)
	tool(t, "send_message", "Post as the Bot to exactly one channel or DM. Optional same-conversation quote. Only send at the user's request.", add, t.send)
	tool(t, "patch_message", "Correct one unique text fragment in a Bot post, keeping its ID, other text and attachments. Preview first, then pass the returned expectedUpdatedAt and apply=true to make the edit.", modify, t.patchMessage)
	tool(t, "edit_message", "Replace the entire text of a Bot-authored message. Preserve any existing links and embeds.", modify, func(ctx context.Context, in edit) (any, error) {
		if err := in.validate(); err != nil {
			return nil, err
		}
		m, err := t.one(ctx, in.Message)
		if err != nil {
			return nil, err
		}
		if m.UserID != t.me {
			return nil, errors.New("only the Bot's own messages can be edited")
		}
		if in.ExpectedUpdatedAt != "" && m.UpdatedAt != in.ExpectedUpdatedAt {
			return nil, errors.New("message changed; read it again")
		}
		return t.change(ctx, "PUT", "/messages/"+m.ID, nil, in.compose)
	})
	tool(t, "delete_message", "Delete a Bot-authored message after explicit confirmation.", modify, func(ctx context.Context, in struct {
		messageRef
		Confirm bool `json:"confirm"`
	}) (any, error) {
		if err := confirm(in.Confirm); err != nil {
			return nil, err
		}
		id, err := t.refID("messages", in.Message)
		if err != nil {
			return nil, err
		}
		return t.change(ctx, "DELETE", "/messages/"+id, nil, nil)
	})
	tool(t, "set_pin", "Pin or unpin a message for the channel.", modify, func(ctx context.Context, in struct {
		messageRef
		Pinned bool `json:"pinned"`
	}) (any, error) {
		id, err := t.refID("messages", in.Message)
		if err != nil {
			return nil, err
		}
		method := "DELETE"
		if in.Pinned {
			method = "POST"
		}
		return t.change(ctx, method, "/messages/"+id+"/pin", nil, nil)
	})
	t.reactionTools()
}
