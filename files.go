package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fileMax = 3 << 20

// traQ may issue a short-lived, signed object URL for an authorized file.
// Construct a fresh unauthenticated request, permit only this exact host,
// and never put the URL in a client error, server log, or tool result.
func (c *client) downloadRedirect(ctx context.Context, redirect *http.Response, byteRange string) (*http.Response, error) {
	target, err := redirect.Location()
	if err != nil || target.User != nil || target.Scheme != "https" || target.Host == "" || target.Host != c.fileHost {
		return nil, errors.New("unexpected traQ storage redirect; check TRAQ_FILE_HOST")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", target.String(), nil)
	if err != nil {
		return nil, errors.New("invalid traQ storage redirect")
	}
	req.Header.Set("Accept-Encoding", "identity")
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("traQ file storage unreachable")
	}
	return resp, nil
}

type fileRef struct {
	File string `json:"file" jsonschema:"traQ file UUID or URL"`
}

func (c *client) fileInfo(ctx context.Context, id string) (object, error) {
	var meta object
	path := "/files/" + id
	if err := c.get(ctx, path+"/meta", nil, &meta); err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, errors.New("missing file metadata")
	}
	meta["url"] = c.origin + path
	return meta, nil
}

func (c *client) media(ctx context.Context, path, format string) (any, error) {
	resp, err := c.request(ctx, "GET", path, nil, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := bounded(resp.Body, fileMax)
	if err != nil {
		return nil, err
	}
	kind := http.DetectContentType(data)
	switch format {
	case "image":
		switch kind {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			return &mcp.ImageContent{MIMEType: kind, Data: data}, nil
		default:
			return nil, errors.New("not a supported image; try thumbnail or metadata")
		}
	case "audio":
		if !strings.HasPrefix(kind, "audio/") {
			return nil, errors.New("not a recognized audio file")
		}
		return &mcp.AudioContent{MIMEType: kind, Data: data}, nil
	}
	return nil, errors.New("invalid format")
}

// Use a byte cursor that always lands at a UTF-8 boundary, even on a long
// single line. This also keeps excerpts small enough for agent contexts.
func (c *client) textFile(ctx context.Context, path string, offset int64, chars int) (any, error) {
	if chars == 0 {
		chars = 12000
	}
	if chars < 1 || chars > 60000 || offset < 0 {
		return nil, errors.New("expected 1-60000 characters and a nonnegative byte offset")
	}
	resp, err := c.request(ctx, "GET", path, nil, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := bounded(resp.Body, fileMax)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) != -1 {
		return nil, errors.New("not UTF-8 text")
	}
	if offset > int64(len(data)) || offset < int64(len(data)) && !utf8.RuneStart(data[offset]) {
		return nil, errors.New("use nextOffset for a valid UTF-8 boundary")
	}
	rest := data[offset:]
	end := len(rest)
	for i := range string(rest) {
		if chars == 0 {
			end = i
			break
		}
		chars--
	}
	out := object{"text": string(rest[:end]), "offset": offset, "size": len(data), "truncated": end < len(rest)}
	if end < len(rest) {
		out["nextOffset"] = offset + int64(end)
	}
	return out, nil
}

func (c *client) fileChunk(ctx context.Context, path string, offset int64) (any, error) {
	const chunk = 256 << 10
	if offset < 0 || offset > 1<<40 {
		return nil, errors.New("invalid byte offset")
	}
	resp, err := c.requestRange(ctx, "GET", path, nil, nil, "", fmt.Sprintf("bytes=%d-%d", offset, offset+chunk-1))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := bounded(resp.Body, chunk)
	if err != nil {
		return nil, err
	}
	total := int64(len(data))
	if resp.StatusCode == http.StatusPartialContent {
		var from, to int64
		n, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &from, &to, &total)
		if err != nil || n != 3 || from != offset || to != offset+int64(len(data))-1 || to >= total {
			return nil, errors.New("unexpected file range")
		}
	} else if offset != 0 {
		return nil, errors.New("file storage does not support ranges")
	}
	out := object{"data": base64.StdEncoding.EncodeToString(data), "offset": offset, "size": total, "type": resp.Header.Get("Content-Type")}
	if next := offset + int64(len(data)); next < total {
		out["nextOffset"] = next
	}
	return out, nil
}

func (c *client) upload(ctx context.Context, method, path, filename, kind string, data []byte, fields map[string]string) (any, error) {
	if len(data) == 0 || len(data) > fileMax {
		return nil, errors.New("expected a non-empty file up to 3 MiB")
	}
	if filename == "" || filename == "." || filename == ".." || strings.ContainsAny(filename, "/\\") || strings.IndexFunc(filename, unicode.IsControl) >= 0 || len(filename) > 255 {
		return nil, errors.New("use a simple filename without a path")
	}
	if kind == "" {
		kind = http.DetectContentType(data)
	}
	mt, _, err := mime.ParseMediaType(kind)
	if err != nil || !strings.Contains(mt, "/") {
		return nil, errors.New("invalid MIME type")
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := writer.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": filename}))
	header.Set("Content-Type", mt)
	part, err := writer.CreatePart(header)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	resp, err := c.request(ctx, method, path, nil, &buf, writer.FormDataContentType())
	if err != nil {
		return nil, err
	}
	out := object{"ok": true}
	if err := decode(resp, &out); err != nil {
		return nil, err
	}
	if id, ok := out["id"].(string); ok {
		out["url"] = c.origin + "/files/" + id
	}
	return out, nil
}

func (t tools) fileTools() {
	tool(t, "list_files", "List files in a channel, in an existing Bot DM, or across the Bot's own uploads with mine=true.", read, func(ctx context.Context, in struct {
		Window
		destination
		Mine bool `json:"mine,omitempty"`
	}) (any, error) {
		q, err := in.query()
		if err != nil {
			return nil, err
		}
		if in.Mine {
			q.Set("mine", "true")
		}
		if in.Channel != "" || in.DM != "" {
			id, err := t.existingChannel(ctx, in.destination)
			if err != nil {
				return nil, err
			}
			q.Set("channelId", id)
		} else if !in.Mine {
			return nil, errors.New("specify channel, dm or mine=true")
		}
		var rows []object
		more, err := t.list(ctx, "/files", q, &rows)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if id, ok := row["id"].(string); ok {
				row["url"] = t.origin + "/files/" + id
			}
		}
		return listResult(rows, more, in.Offset+len(rows)), nil
	})
	tool(t, "get_file", "Read file metadata or preview a thumbnail, image, audio or UTF-8 text. Use metadata first for large files.", read, func(ctx context.Context, in struct {
		fileRef
		Format string `json:"format,omitempty" jsonschema:"meta (default), thumbnail, image, audio, text (3 MiB max) or base64 (256 KiB pages)"`
		Offset int64  `json:"offset,omitempty" jsonschema:"Byte offset for text or base64, from nextOffset"`
		Chars  int    `json:"maxChars,omitempty" jsonschema:"Text characters per page, default 12000, max 60000"`
	}) (any, error) {
		id, err := t.refID("files", in.File)
		if err != nil {
			return nil, err
		}
		path := "/files/" + id
		if in.Format == "text" {
			return t.textFile(ctx, path, in.Offset, in.Chars)
		}
		if in.Offset != 0 && in.Format != "base64" {
			return nil, errors.New("offset requires text or base64")
		}
		switch in.Format {
		case "", "meta":
			return t.fileInfo(ctx, id)
		case "thumbnail":
			return t.media(ctx, path+"/thumbnail", "image")
		case "base64":
			return t.fileChunk(ctx, path, in.Offset)
		case "image", "audio":
			return t.media(ctx, path, in.Format)
		default:
			return nil, errors.New("unknown file format")
		}
	})
	tool(t, "upload_file", "Upload to a channel or DM. Returns a file link without posting it. To share, include the link in send_message.", add, func(ctx context.Context, in struct {
		destination
		Name   string `json:"name" jsonschema:"Filename, no local paths"`
		Text   string `json:"text,omitempty" jsonschema:"UTF-8 contents, mutually exclusive with base64"`
		Base64 string `json:"base64,omitempty" jsonschema:"Binary contents, up to 3 MiB decoded"`
		MIME   string `json:"mime,omitempty" jsonschema:"Optional MIME type"`
	}) (any, error) {
		if (in.Text == "") == (in.Base64 == "") {
			return nil, errors.New("use exactly one of text or base64")
		}
		data := []byte(in.Text)
		if in.Base64 != "" {
			b, err := base64.StdEncoding.DecodeString(in.Base64)
			if err != nil {
				return nil, errors.New("invalid base64")
			}
			data = b
		}
		path, err := t.messagePath(ctx, in.destination)
		if err != nil {
			return nil, err
		}
		id, err := t.conversationID(ctx, path, true)
		if err != nil {
			return nil, err
		}
		return t.upload(ctx, "POST", "/files", in.Name, in.MIME, data, map[string]string{"channelId": id})
	})
	tool(t, "delete_file", "Delete a Bot upload after explicit confirmation.", modify, func(ctx context.Context, in struct {
		fileRef
		Confirm bool `json:"confirm"`
	}) (any, error) {
		if err := confirm(in.Confirm); err != nil {
			return nil, err
		}
		id, err := t.refID("files", in.File)
		if err != nil {
			return nil, err
		}
		var meta struct{ UploaderID string }
		if err := t.get(ctx, "/files/"+id+"/meta", nil, &meta); err != nil {
			return nil, err
		}
		if meta.UploaderID != t.me {
			return nil, errors.New("not uploaded by this Bot")
		}
		return t.change(ctx, "DELETE", "/files/"+id, nil, nil)
	})
	tool(t, "set_icon", "Replace the Bot's profile icon or a Bot-managed group icon.", modify, func(ctx context.Context, in struct {
		Group  string `json:"group,omitempty" jsonschema:"Omit to update the Bot itself"`
		Base64 string `json:"base64" jsonschema:"Image bytes as base64, up to 2 MiB"`
	}) (any, error) {
		data, err := base64.StdEncoding.DecodeString(in.Base64)
		if err != nil || len(data) > 2<<20 || !strings.HasPrefix(http.DetectContentType(data), "image/") {
			return nil, errors.New("expected a base64 image up to 2 MiB")
		}
		path := "/users/me/icon"
		if in.Group != "" {
			id, err := t.groupID(ctx, in.Group)
			if err != nil {
				return nil, err
			}
			path = "/groups/" + id + "/icon"
		}
		return t.upload(ctx, "PUT", path, "icon", "", data, nil)
	})
}
