package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func invoke(ctx context.Context, s *mcp.ClientSession, name string, args map[string]any) (any, error) {
	r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, err
	}
	if r.IsError {
		if len(r.Content) > 0 {
			if msg, ok := r.Content[0].(*mcp.TextContent); ok {
				return nil, errors.New(msg.Text)
			}
		}
		return nil, errors.New("tool failed")
	}
	if r.StructuredContent != nil {
		return r.StructuredContent, nil
	}
	return r.Content, nil
}

func upload(ctx context.Context, s *mcp.ClientSession, file, channel, dm string) error {
	if (channel == "") == (dm == "") {
		return errors.New("choose -channel or -dm")
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	const limit = 3 << 20
	if !info.Mode().IsRegular() || info.Size() > limit {
		return errors.New("expected a regular file up to 3 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) > limit {
		return errors.New("empty or oversized input")
	}
	result, err := invoke(ctx, s, "upload_file", map[string]any{
		"name": filepath.Base(file), "base64": base64.StdEncoding.EncodeToString(data), "channel": channel, "dm": dm,
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func download(ctx context.Context, s *mcp.ClientSession, ref, out string) error {
	if out == "" {
		return errors.New("use -out with a new local file path")
	}
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	complete := false
	defer func() {
		if !complete {
			f.Close()
			os.Remove(out)
		}
	}()
	var size, offset int64
	for {
		result, err := invoke(ctx, s, "get_file", map[string]any{"file": ref, "format": "base64", "offset": offset})
		if err != nil {
			return err
		}
		var chunk struct {
			Data         []byte
			Size, Offset int64
			NextOffset   *int64
		}
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			return err
		}
		if offset == 0 {
			size = chunk.Size
		}
		if chunk.Offset != offset || chunk.Size != size || size > 30<<20 || len(chunk.Data) == 0 {
			return errors.New("invalid file page or size over 30 MiB")
		}
		if _, err := f.Write(chunk.Data); err != nil {
			return err
		}
		offset += int64(len(chunk.Data))
		if chunk.NextOffset == nil {
			if offset != size {
				return errors.New("incomplete file")
			}
			break
		}
		if *chunk.NextOffset != offset || offset >= size {
			return errors.New("invalid file cursor")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	complete = true
	fmt.Fprintf(os.Stderr, "Downloaded %d bytes\n", size)
	return nil
}

// Writes one metadata record per event. All outgoing actions are explicit.
func follow(ctx context.Context, s *mcp.ClientSession, after, events, channel string) error {
	cursor := after
	args := map[string]any{"waitSeconds": 20, "limit": 100}
	if events != "" {
		types := strings.Split(events, ",")
		for i, event := range types {
			types[i] = strings.ToUpper(strings.TrimSpace(event))
			if types[i] == "" {
				return errors.New("empty event name")
			}
		}
		args["types"] = types
	}
	if channel != "" {
		data, err := invoke(ctx, s, "get_channel", map[string]any{"channel": channel, "limit": 1})
		if err != nil {
			return err
		}
		info, _ := data.(map[string]any)
		id, _ := info["id"].(string)
		if id == "" {
			return errors.New("could not resolve event channel")
		}
		args["channelId"] = id
	}
	encoder := json.NewEncoder(os.Stdout)
	for {
		args["after"] = cursor
		raw, err := invoke(ctx, s, "bot_events", args)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		data, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		var page struct {
			Items                    []json.RawMessage
			NextCursor               string
			CursorExpired, Connected bool
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return err
		}
		if page.CursorExpired {
			fmt.Fprintln(os.Stderr, "Event cursor expired; some events may be missing")
		}
		for _, event := range page.Items {
			if err := encoder.Encode(event); err != nil {
				return err
			}
		}
		cursor = page.NextCursor
		if !page.Connected {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
			}
		}
	}
}
