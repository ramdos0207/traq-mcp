// Command traq-client connects stdio-only clients to a deployed traq-mcp.
// The client only needs its own MCP key; it never handles a Bot token.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer struct {
	value     string
	transport http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "Bearer "+b.value)
	return b.transport.RoundTrip(req)
}

// Only override TCP dialing. HTTP Host, TLS SNI and certificate verification
// still use the endpoint's hostname. Never retry a submitted write.
func transport(origins string) (*http.Transport, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if origins == "" {
		return tr, nil
	}
	ips := strings.Split(origins, ",")
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			return nil, errors.New("expected comma-separated IP addresses for -resolve")
		}
	}
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		dialer := net.Dialer{Timeout: 4 * time.Second}
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, errors.New("no configured ingress answered")
	}
	return tr, nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	endpoint := flag.String("url", os.Getenv("TRAQ_MCP_URL"), "HTTPS URL of traq-mcp")
	origins := flag.String("resolve", os.Getenv("TRAQ_MCP_RESOLVE"), "optional direct ingress IP addresses, comma-separated")
	keyFile := flag.String("key-file", "", "private file containing just the MCP key (otherwise TRAQ_MCP_KEY)")
	readOnly := flag.Bool("read-only", false, "use read.key with saved endpoint and require read-only access on the server")
	check := flag.Bool("check", false, "verify the bot identity and list available tools")
	describe := flag.String("describe", "", "show a tool's arguments, description and annotations as JSON")
	call := flag.String("call", "", "invoke one tool, reading JSON arguments from stdin")
	sendFile := flag.String("upload", "", "upload a local file without posting")
	channel := flag.String("channel", "", "channel path or UUID for -check, -follow, -upload or -export")
	dm := flag.String("dm", "", "DM counterpart login or UUID for -upload or -export")
	export := flag.Bool("export", false, "export a channel or DM to a local Markdown file")
	since := flag.String("since", "", "start of export (RFC3339, YYYY-MM-DD JST, -24h)")
	until := flag.String("until", "", "end of export (defaults to now)")
	limit := flag.Int("limit", 50, "maximum posts to export (1-500)")
	ref := flag.String("download", "", "download a traQ file UUID or URL")
	out := flag.String("out", "", "new file to create for -download or -export")
	watch := flag.Bool("follow", false, "print new Bot event metadata as JSON lines")
	after := flag.String("after", "now", "starting cursor for -follow")
	events := flag.String("types", "", "comma-separated event names for -follow")
	flag.Parse()
	actions := 0
	for _, active := range []bool{*check, *describe != "", *call != "", *sendFile != "", *ref != "", *watch, *export} {
		if active {
			actions++
		}
	}
	if actions > 1 || flag.NArg() != 0 {
		return errors.New("select one action; see -help")
	}
	if (*events != "" || *after != "now") && !*watch {
		return errors.New("-types and -after require -follow")
	}
	if *channel != "" && !*export && *sendFile == "" && !*watch && !*check {
		return errors.New("-channel requires -check, -export, -upload or -follow")
	}
	if *dm != "" && !*export && *sendFile == "" {
		return errors.New("-dm requires -export or -upload; use -types DIRECT_MESSAGE_CREATED for DM events")
	}
	if (*since != "" || *until != "" || *limit != 50) && !*export {
		return errors.New("-since, -until and -limit require -export")
	}
	if *out != "" && !*export && *ref == "" {
		return errors.New("-out requires -export or -download")
	}
	// The saved key is paired only with the saved URL. Never send it to a
	// different endpoint supplied by flags or environment variables.
	key := os.Getenv("TRAQ_MCP_KEY")
	if *endpoint == "" && *keyFile == "" && key == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(dir, "traq-mcp")
		data, err := os.ReadFile(filepath.Join(dir, "endpoint"))
		if err != nil {
			return errors.New("provide -url and -key-file, TRAQ_MCP_URL and TRAQ_MCP_KEY, or save endpoint and local.key in the traq-mcp config directory")
		}
		*endpoint = strings.TrimSpace(string(data))
		*keyFile = filepath.Join(dir, "local.key")
		if *readOnly {
			*keyFile = filepath.Join(dir, "read.key")
		}
	}
	u, err := url.Parse(*endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("provide an HTTPS -url or TRAQ_MCP_URL")
	}
	if *keyFile != "" {
		f, err := os.Open(*keyFile)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() > 4096 {
			return errors.New("expected a key file, up to 4 KiB")
		}
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		if err != nil {
			return err
		}
		if len(data) > 4096 {
			return errors.New("key file too large")
		}
		key = strings.TrimSpace(string(data))
	}
	if len(key) < 32 || strings.ContainsAny(key, " \t\n\r") {
		return errors.New("expected a single MCP key in TRAQ_MCP_KEY or -key-file")
	}
	tr, err := transport(*origins)
	if err != nil {
		return err
	}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{Transport: bearer{key, tr}, Timeout: 70 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	impl := &mcp.Implementation{Name: "traq-client", Version: "1.0.0"}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	session, err := mcp.NewClient(impl, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: *endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		return fmt.Errorf("connect to traq-mcp: %w", err)
	}
	defer session.Close()
	if *readOnly {
		// Require the server itself to enforce the policy even if a full-access
		// key was accidentally supplied via the environment.
		data, err := invoke(ctx, session, "get_me", map[string]any{})
		if err != nil {
			return err
		}
		me, _ := data.(map[string]any)
		status, _ := me["mcp"].(map[string]any)
		if status["readOnly"] != true {
			return errors.New("server did not confirm read-only access; use an MCP_READ_KEY credential")
		}
	}
	if *export {
		return exportMarkdown(ctx, session, exportOptions{channel: *channel, dm: *dm, since: *since, until: *until, limit: *limit, out: *out})
	}
	if *sendFile != "" {
		return upload(ctx, session, *sendFile, *channel, *dm)
	}
	if *ref != "" {
		return download(ctx, session, *ref, *out)
	}
	if *watch {
		return follow(ctx, session, *after, *events, *channel)
	}
	if *check || *describe != "" {
		var names []string
		for item, err := range session.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			if item.Name == *describe {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(item)
			}
			names = append(names, item.Name)
		}
		if *describe != "" {
			return errors.New("unknown or unavailable tool; use -check to list tools")
		}
		args := map[string]any{}
		if *channel != "" {
			args["channel"] = *channel
		}
		data, err := invoke(ctx, session, "get_me", args)
		if err != nil {
			return err
		}
		identity, ok := data.(map[string]any)
		if !ok || identity["bot"] != true {
			return errors.New("could not verify Bot identity")
		}
		fmt.Printf("Connected as @%v (%d tools)\n", identity["name"], len(names))
		if status, ok := identity["mcp"].(map[string]any); ok {
			fmt.Printf("traq-mcp %v · read-only=%v\n", status["version"], status["readOnly"])
			if status["eventsEnabled"] == true {
				fmt.Printf("WebSocket connected=%v · disconnects=%v · buffered=%v\n", status["connected"], status["disconnects"], status["bufferedEvents"])
			}
			if member, ok := status["membership"].(map[string]any); ok {
				fmt.Printf("Channel %v · joined=%v\n", member["channelId"], member["joined"])
			}
		}
		fmt.Println(strings.Join(names, ", "))
		return nil
	}
	if *call != "" {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, (6<<20)+1))
		if err != nil {
			return err
		}
		if len(data) > 6<<20 {
			return errors.New("input exceeds 6 MiB")
		}
		var args map[string]any
		if err := json.Unmarshal(data, &args); err != nil || args == nil {
			return errors.New("expected a JSON object on stdin")
		}
		result, err := invoke(ctx, session, *call, args)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}

	proxy := mcp.NewServer(impl, &mcp.ServerOptions{Instructions: session.InitializeResult().Instructions})
	for item, err := range session.Tools(ctx, nil) {
		if err != nil {
			return err
		}
		proxy.AddTool(item, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return session.CallTool(ctx, &mcp.CallToolParams{Name: item.Name, Arguments: r.Params.Arguments})
		})
	}
	for prompt, err := range session.Prompts(ctx, nil) {
		if err != nil {
			return err
		}
		proxy.AddPrompt(prompt, func(ctx context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return session.GetPrompt(ctx, r.Params)
		})
	}
	read := func(ctx context.Context, r *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return session.ReadResource(ctx, r.Params)
	}
	for resource, err := range session.Resources(ctx, nil) {
		if err != nil {
			return err
		}
		proxy.AddResource(resource, read)
	}
	for template, err := range session.ResourceTemplates(ctx, nil) {
		if err != nil {
			return err
		}
		proxy.AddResourceTemplate(template, read)
	}
	return proxy.Run(ctx, &mcp.StdioTransport{})
}
