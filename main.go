package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"
)

var version = "dev"

func main() {
	listen := flag.String("listen", "", "serve Streamable HTTP on this address instead of stdio")
	pair := flag.Bool("chatgpt-code", false, "issue a single-use ChatGPT connection code valid for 5 minutes")
	revoke := flag.Bool("chatgpt-revoke", false, "revoke all ChatGPT grants and pending requests")
	flag.Parse()
	if *pair || *revoke {
		cmd := "pair"
		if *revoke {
			cmd = "revoke"
		}
		if err := chatGPTAdmin(os.Getenv("MCP_OAUTH_DIR"), cmd); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *listen); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, listen string) error {
	api, err := newAPI(os.Getenv("TRAQ_ORIGIN"), os.Getenv("TRAQ_BOT_TOKEN"), os.Getenv("TRAQ_BOT_ID"))
	if err != nil {
		return err
	}
	api.fileHost = os.Getenv("TRAQ_FILE_HOST")
	if api.fileHost == "" && api.origin == "https://q.trap.jp" {
		api.fileHost = "traq.s3.ap-northeast-1.wasabisys.com"
	}
	readOnly, err := strconv.ParseBool(envDefault("MCP_READ_ONLY", "false"))
	if err != nil {
		return errors.New("invalid MCP_READ_ONLY")
	}
	var keys []key
	if listen != "" {
		keys, err = loadKeys(api.token)
		if err != nil {
			return err
		}
	}
	// Fail closed if a human access token was configured by mistake.
	var me struct {
		ID  string
		Bot bool
	}
	if err := api.get(ctx, "/users/me", nil, &me); err != nil {
		return fmt.Errorf("checking Bot identity: %w", err)
	}
	if !me.Bot || !uuid.MatchString(me.ID) {
		return errors.New("TRAQ_BOT_TOKEN must belong to a traQ Bot")
	}
	api.me = me.ID
	events, err := strconv.ParseBool(envDefault("TRAQ_EVENTS", "false"))
	if err != nil {
		return errors.New("invalid TRAQ_EVENTS")
	}
	if events {
		api.events = &inbox{items: make([]botEvent, 0, 256), changed: make(chan struct{})}
		go api.watch(ctx)
	}
	if listen == "" {
		return newServer(api, readOnly).Run(ctx, &mcp.StdioTransport{})
	}

	var oauth *chatGPT
	if issuer, dir := os.Getenv("MCP_PUBLIC_ORIGIN"), os.Getenv("MCP_OAUTH_DIR"); issuer != "" || dir != "" {
		oauth, err = openChatGPT(dir, issuer, api.origin+"/users/"+api.me, readOnly)
		if err != nil {
			return err
		}
		defer oauth.close()
	}
	srv := &http.Server{Addr: listen, Handler: httpHandler(api, keys, readOnly, oauth),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second,
		WriteTimeout: 65 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 32 << 10}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	log.Printf("traq-mcp %s listening on %s", version, listen)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		closeCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		return srv.Shutdown(closeCtx)
	}
}

func envDefault(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

type key struct {
	hash     [32]byte
	readOnly bool
}

func loadKeys(botToken string) ([]key, error) {
	var keys []key
	for _, name := range []string{"MCP_CLAUDE_KEY", "MCP_LOCAL_KEY", "MCP_READ_KEY"} {
		v := os.Getenv(name)
		if v == "" {
			continue
		}
		if len(v) < 32 || strings.ContainsAny(v, " \t\r\n") || v == botToken {
			return nil, fmt.Errorf("%s needs an independent random key of at least 32 characters", name)
		}
		hash := sha256.Sum256([]byte(v))
		for _, k := range keys {
			if k.hash == hash {
				return nil, errors.New("duplicate MCP keys")
			}
		}
		keys = append(keys, key{hash, name == "MCP_READ_KEY"})
	}
	if len(keys) == 0 {
		return nil, errors.New("HTTP requires at least one MCP key")
	}
	return keys, nil
}

func httpHandler(api *client, keys []key, readOnly bool, oauth *chatGPT) http.Handler {
	reader := newServer(api, true)
	writer := reader
	if !readOnly {
		writer = newServer(api, false)
	}
	stream := func(s *mcp.Server) http.Handler {
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
			&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 6 << 20, PropagateRequestCancellation: true})
	}
	read, write := stream(reader), stream(writer)
	limit := rate.NewLimiter(8, 32)
	slots := make(chan struct{}, 6)
	mux := http.NewServeMux()
	var chatRead, chatWrite http.Handler
	challenge := `Bearer realm="traq-mcp"`
	if oauth != nil {
		chatRead = stream(serverFor(api, true, true))
		chatWrite = chatRead
		if !readOnly {
			chatWrite = stream(serverFor(api, false, true))
		}
		oauth.routes(mux)
		challenge += `, resource_metadata="` + oauth.issuer + `/.well-known/oauth-protected-resource/mcp", scope="traq offline_access"`
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if origin := r.Header.Get("Origin"); origin != "" && origin != "https://"+r.Host {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		hash := sha256.Sum256([]byte(value))
		var h http.Handler
		for _, k := range keys {
			if subtle.ConstantTimeCompare(hash[:], k.hash[:]) == 1 {
				h = write
				if k.readOnly {
					h = read
				}
			}
		}
		if h == nil && oauth != nil {
			if ro, ok := oauth.access(value); ok {
				h = chatWrite
				if ro {
					h = chatRead
				}
			}
		}
		if h == nil || !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 {
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if limit.Allow() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				r.Header.Del("Authorization")
				h.ServeHTTP(w, r)
				return
			default:
			}
		}
		w.Header().Set("Retry-After", "1")
		http.Error(w, "busy", http.StatusTooManyRequests)
	})
	return mux
}
