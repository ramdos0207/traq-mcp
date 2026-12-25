package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type exportOptions struct {
	channel, dm, since, until, out string
	limit                          int
}

type exportedMessage struct {
	ID, Author, URL, Text string
	CreatedAt             time.Time
	EditedAt              *time.Time
	Pinned, Truncated     bool
	Reactions             map[string]int
}

// A fixed upper bound makes descending offset pages stable as new posts arrive.
// Keep raw HTML, embeds and image links inert inside code fences in the export.
func exportMarkdown(ctx context.Context, s *mcp.ClientSession, opts exportOptions) error {
	if (opts.channel == "") == (opts.dm == "") {
		return errors.New("choose -channel or -dm")
	}
	if opts.limit < 1 || opts.limit > 500 || opts.out == "" {
		return errors.New("specify a new -out path and -limit 1-500")
	}
	if opts.until == "" || opts.until == "now" {
		opts.until = time.Now().UTC().Format(time.RFC3339Nano)
	}
	posts := make([]exportedMessage, 0, opts.limit)
	name := opts.channel
	if name == "" {
		name = "DM " + opts.dm
	}
	seen := map[string]bool{}
	offset := 0
	more := true
	for len(posts) < opts.limit && more {
		// At most 6 full posts per call even for Markdown with many escaped characters.
		args := map[string]any{"channel": opts.channel, "dm": opts.dm, "since": opts.since, "until": opts.until, "order": "desc",
			"maxChars": 10000, "limit": min(6, opts.limit-len(posts)), "offset": offset}
		response, err := invoke(ctx, s, "list_messages", args)
		if err != nil {
			return err
		}
		var page struct {
			Items                   []exportedMessage
			HasMore                 bool
			NextOffset              int
			ChannelID, Since, Until string
		}
		b, err := json.Marshal(response)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return err
		}
		// Pin the resolved conversation and absolute date bounds across all
		// pages, even when a channel is renamed or a relative date was used.
		if page.ChannelID == "" || page.Until == "" {
			return errors.New("export requires a traq-mcp server with history boundaries")
		}
		if offset > 0 && page.ChannelID != opts.channel {
			return errors.New("conversation changed during export")
		}
		opts.channel, opts.dm = page.ChannelID, ""
		opts.since, opts.until = page.Since, page.Until
		for _, m := range page.Items {
			if m.ID == "" || m.CreatedAt.IsZero() {
				return errors.New("invalid history item")
			}
			if m.Truncated {
				return errors.New("incomplete message in export; use a server supporting maxChars=10000")
			}
			if !seen[m.ID] {
				posts = append(posts, m)
				seen[m.ID] = true
			}
		}
		more = page.HasMore
		if more {
			if page.NextOffset <= offset || page.NextOffset > 1000 {
				return errors.New("unexpected history cursor")
			}
			offset = page.NextOffset
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
	slices.Reverse(posts)
	var doc strings.Builder
	fmt.Fprintf(&doc, "# traQ %s\n\n%d 件・日本時間・古い順\n\n", strings.ReplaceAll(name, "\n", " "), len(posts))
	if more {
		doc.WriteString("> 指定範囲にはさらに古い投稿があります。\n\n")
	}
	jst := time.FixedZone("JST", 9*3600)
	for _, m := range posts {
		fmt.Fprintf(&doc, "## %s · [%s](%s)", m.Author, m.CreatedAt.In(jst).Format("2006-01-02 15:04:05"), m.URL)
		if m.Pinned {
			doc.WriteString(" · 📌")
		}
		if m.EditedAt != nil {
			fmt.Fprintf(&doc, " · 編集 %s", m.EditedAt.In(jst).Format("2006-01-02 15:04:05"))
		}
		fence := "```"
		for strings.Contains(m.Text, fence) {
			fence += "`"
		}
		fmt.Fprintf(&doc, "\n\n%s\n%s\n%s\n\n", fence, m.Text, fence)
		if len(m.Reactions) > 0 {
			stamps := make([]string, 0, len(m.Reactions))
			for name, count := range m.Reactions {
				stamps = append(stamps, fmt.Sprintf("%s × %d", name, count))
			}
			slices.Sort(stamps)
			doc.WriteString(strings.Join(stamps, "  ·  ") + "\n\n")
		}
	}
	f, err := os.OpenFile(opts.out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(doc.String())
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(opts.out)
		return err
	}
	fmt.Fprintf(os.Stderr, "Exported %d messages\n", len(posts))
	return nil
}
