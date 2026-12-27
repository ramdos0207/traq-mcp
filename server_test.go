package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	channelUUID = "11111111-1111-4111-8111-111111111111"
	botUUID     = "22222222-2222-4222-8222-222222222222"
	messageUUID = "33333333-3333-4333-8333-333333333333"
	aliceUUID   = "44444444-4444-4444-8444-444444444444"
)

func mockClient(t *testing.T) *client {
	t.Helper()
	var groups []string
	for i := range 12 {
		groups = append(groups, fmt.Sprintf("55555555-5555-4555-8555-%012d", i))
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-bot" {
			t.Error("wrong upstream authorization")
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		msg := object{"id": messageUUID, "userId": botUUID, "channelId": channelUUID, "content": "hi", "createdAt": "2026-01-01T01:01:01Z"}
		var data any
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case "GET /users/me":
			data = object{"id": botUUID, "bot": true}
		case "GET /users":
			data = []object{{"name": "BOT_test", "state": 1, "id": botUUID, "bot": true}}
			if r.URL.Query().Get("name") == "alice" {
				data = []object{{"name": "alice", "id": aliceUUID}}
			}
		case "GET /users/" + aliceUUID:
			data = object{"id": aliceUUID, "groups": groups}
		case "GET /users/" + botUUID:
			data = object{"id": botUUID, "groups": []string{}}
		case "GET /users/" + channelUUID:
			w.WriteHeader(http.StatusNotFound)
			return
		case "GET /channels":
			data = object{"public": []object{{"id": channelUUID, "name": "test"}}}
		case "GET /messages":
			q := r.URL.Query()
			data = object{"totalHits": 1, "hits": []object{msg}}
			switch q.Get("to") {
			case aliceUUID:
				want := url.Values{
					"to": append([]string{aliceUUID}, groups...),
					"in": {channelUUID}, "after": {"2026-01-01T00:00:00+09:00"},
					"limit": {"1"}, "offset": {"2"},
				}
				if q.Encode() != want.Encode() {
					t.Errorf("group mention search: got %v, want %v", q, want)
				}
				data = object{"totalHits": 5, "hits": []object{msg}}
			case botUUID:
				if len(q["to"]) != 1 || q.Has("after") || q.Has("before") {
					t.Errorf("bad direct mention search: %v", q)
				}
			default:
				if q.Has("to") || q.Get("in") != channelUUID || q.Get("after") != "2026-01-01T00:00:00+09:00" || q.Get("bot") != "false" || q.Get("from") != botUUID {
					t.Errorf("bad search: %v", q)
				}
			}
		case "POST /channels/" + channelUUID + "/messages":
			var d compose
			if json.NewDecoder(r.Body).Decode(&d) != nil || d.Content != "hi" || d.Embed {
				t.Error("bad post body")
			}
			data = msg
		case "GET /channels/" + channelUUID + "/messages":
			if r.URL.Query().Get("limit") != "5" {
				t.Error("incorrect page size")
			}
			w.Header().Set("X-TRAQ-More", "true")
			data = []object{msg}
		case "POST /files":
			f, h, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			if string(b) != "内容" || h.Filename != "文書.txt" || r.FormValue("channelId") != channelUUID {
				t.Error("invalid multipart upload")
			}
			data = object{"id": messageUUID}
		default:
			t.Errorf("unexpected API call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(data)
	}))
	t.Cleanup(server.Close)
	c, err := newAPI(server.URL, "test-bot", botUUID)
	if err != nil {
		t.Fatal(err)
	}
	c.http = server.Client()
	c.me = botUUID
	return c
}

func TestSession(t *testing.T) {
	ctx := t.Context()
	c := mockClient(t)
	server := newServer(c, false)
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cli := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := cli.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d tools", len(list.Tools))
	for _, test := range []struct {
		name string
		in   object
		want string
	}{
		{"find_channels", object{"query": "Tes", "limit": 3}, "#test"},
		{"find_users", object{"query": "BOT", "bot": true}, "BOT_test"},
		{"send_message", object{"channel": "#test", "content": "hi"}, "/messages/" + messageUUID},
		{"search_messages", object{"from": []string{"@BOT_test"}, "after": "2026-01-01", "bot": false, "channel": "#test"}, "@BOT_test"},
		{"search_mentions", object{"user": "@alice", "after": "2026-01-01", "channel": "#test", "limit": 1, "offset": 2}, `"nextOffset":3`},
		{"search_mentions", object{"user": botUUID}, "/messages/" + messageUUID},
		{"list_messages", object{"limit": 5, "channel": "#test"}, "nextOffset"},
		{"upload_file", object{"channel": "#test", "name": "文書.txt", "text": "内容"}, "/files/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, err := session.CallTool(ctx, &mcp.CallToolParams{Name: test.name, Arguments: test.in})
			if err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(r)
			if r.IsError || r.StructuredContent == nil || !strings.Contains(string(b), test.want) {
				t.Errorf("unexpected result: %s", b)
			}
		})
	}
}

func TestSearchMentionsRequiresProfile(t *testing.T) {
	c := mockClient(t)
	for _, user := range []string{"", "@unknown", channelUUID} {
		if _, err := c.searchMentions(t.Context(), mentionSearchInput{User: user}); err == nil {
			t.Errorf("expected error for user %q", user)
		}
	}
}

func TestAuth(t *testing.T) {
	c := mockClient(t)
	secret := strings.Repeat("x", 40)
	handler := httpHandler(c, []key{{sha256.Sum256([]byte(secret)), true}}, false, nil)
	for _, test := range []struct {
		token, origin string
		code          int
	}{
		{"", "", 401}, {"test-bot", "", 401}, {secret, "https://invalid.example", 403}, {secret, "", 200},
	} {
		req := httptest.NewRequestWithContext(context.Background(), "POST", "https://server.example/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list","id":1,"params":{}}`))
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+test.token)
		req.Header.Set("Origin", test.origin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != test.code {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		if w.Code == 200 && (strings.Contains(w.Body.String(), `"name":"send_message"`) ||
			!strings.Contains(w.Body.String(), `"name":"get_me"`) ||
			!strings.Contains(w.Body.String(), `"name":"search_mentions"`)) {
			t.Fatal("wrong tool set")
		}
	}
}
