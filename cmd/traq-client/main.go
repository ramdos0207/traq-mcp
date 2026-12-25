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
	check := flag.Bool("check", false, "verify the bot identity and list available tools")
	call := flag.String("call", "", "invoke one tool, reading JSON arguments from stdin")
	sendFile := flag.String("upload", "", "upload a local file without posting")
	channel := flag.String("channel", "", "channel path or UUID for -upload")
	dm := flag.String("dm", "", "recipient login or UUID for a DM upload")
	ref := flag.String("download", "", "download a traQ file UUID or URL")
	out := flag.String("out", "", "new file to create for -download")
	watch := flag.Bool("follow", false, "print new Bot event metadata as JSON lines")
	after := flag.String("after", "now", "starting cursor for -follow")
	flag.Parse()
	actions := 0
	for _, active := range []bool{*check, *call != "", *sendFile != "", *ref != "", *watch} {
		if active {
			actions++
		}
	}
	if actions > 1 || flag.NArg() != 0 {
		return errors.New("select one action; see -help")
	}
	u, err := url.Parse(*endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("provide an HTTPS -url or TRAQ_MCP_URL")
	}
	key := os.Getenv("TRAQ_MCP_KEY")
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
		data, err := io.ReadAll(f)
		if err != nil {
			return err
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
	if *sendFile != "" {
		return upload(ctx, session, *sendFile, *channel, *dm)
	}
	if *ref != "" {
		return download(ctx, session, *ref, *out)
	}
	if *watch {
		return follow(ctx, session, *after)
	}
	if *check {
		var names []string
		for item, err := range session.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			names = append(names, item.Name)
		}
		resp, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_me"})
		if err != nil {
			return err
		}
		identity, ok := resp.StructuredContent.(map[string]any)
		if resp.IsError || !ok || identity["bot"] != true {
			return errors.New("could not verify Bot identity")
		}
		fmt.Printf("Connected as @%v (%d tools)\n%s\n", identity["name"], len(names), strings.Join(names, ", "))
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
