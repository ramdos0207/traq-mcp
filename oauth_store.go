package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/time/rate"
)

// One personal Bot, one active grant per dynamically registered ChatGPT client.
// Only hashes of secrets, tokens and spent refresh tokens go to disk.
type oauthClient struct {
	Redirects                  []string
	Method, SecretHash, Issuer string
	Subject                    string
	LastUsed                   int64
	AccessHash, RefreshHash    string
	AccessUntil, RefreshUntil  int64
	ReadOnly                   bool
	Scope                      string
	Used                       []string
}
type approval struct {
	Client, Redirect, Challenge, State, Scope string
	Deadline                                  time.Time
	ReadOnly                                  bool
}
type chatGPT struct {
	issuer, resource, subject            string
	readOnly                             bool
	db                                   *bolt.DB
	socket                               net.Listener
	registerLimit, authLimit, tokenLimit *rate.Limiter
	mu                                   sync.Mutex
	pairingHash                          string
	pairingUntil                         time.Time
	requests, codes                      map[string]approval
}

var clientsBucket = []byte("chatgpt-v1")
var errGrant = errors.New("invalid OAuth grant")
var errCapacity = errors.New("registration capacity reached")

func secretHash(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func secretMatches(token, hash string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(secretHash(token)), []byte(hash)) == 1
}

func openChatGPT(dir, issuer, subject string, readOnly bool) (*chatGPT, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || issuer != "https://"+u.Host || !filepath.IsAbs(dir) {
		return nil, errors.New("set MCP_PUBLIC_ORIGIN to a bare HTTPS origin and MCP_OAUTH_DIR to an absolute directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(dir, "chatgpt.db"), 0600, &bolt.Options{Timeout: time.Second * 5})
	if err != nil {
		return nil, err
	}
	if err := db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucketIfNotExists(clientsBucket); return err }); err != nil {
		db.Close()
		return nil, err
	}
	// The database lock ensures the previous process no longer owns this socket.
	path := filepath.Join(dir, "admin.sock")
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
	socket, err := net.Listen("unix", path)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		socket.Close()
		db.Close()
		return nil, err
	}
	a := &chatGPT{issuer: issuer, resource: issuer + "/mcp", subject: subject, readOnly: readOnly, db: db, socket: socket,
		registerLimit: rate.NewLimiter(rate.Every(10*time.Second), 10), authLimit: rate.NewLimiter(2, 20), tokenLimit: rate.NewLimiter(5, 20),
		requests: map[string]approval{}, codes: map[string]approval{}}
	go a.admin()
	return a, nil
}

func (a *chatGPT) close() {
	a.socket.Close()
	a.db.Close()
}

// Only a local operator (kubectl exec) can mint a short-lived pairing code
// or revoke the grants. There is no public password endpoint for these actions.
func (a *chatGPT) admin() {
	for {
		conn, err := a.socket.Accept()
		if err != nil {
			return
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		cmd, _ := bufio.NewReader(io.LimitReader(conn, 32)).ReadString('\n')
		switch cmd {
		case "pair\n":
			code := rand.Text()
			a.mu.Lock()
			a.pairingHash = secretHash(code)
			a.pairingUntil = time.Now().Add(5 * time.Minute)
			a.mu.Unlock()
			fmt.Fprintln(conn, code)
		case "revoke\n":
			a.mu.Lock()
			a.pairingHash = ""
			clear(a.codes)
			clear(a.requests)
			err = a.db.Update(func(tx *bolt.Tx) error {
				b := tx.Bucket(clientsBucket)
				var updates []struct{ k, v []byte }
				if err := b.ForEach(func(k, v []byte) error {
					var c oauthClient
					if err := json.Unmarshal(v, &c); err != nil {
						return err
					}
					c.AccessHash, c.RefreshHash, c.Used = "", "", nil
					c.AccessUntil, c.RefreshUntil = 0, 0
					data, err := json.Marshal(c)
					updates = append(updates, struct{ k, v []byte }{append([]byte{}, k...), data})
					return err
				}); err != nil {
					return err
				}
				for _, u := range updates {
					if err := b.Put(u.k, u.v); err != nil {
						return err
					}
				}
				return nil
			})
			a.mu.Unlock()
			if err == nil {
				fmt.Fprintln(conn, "revoked")
			}
		}
		conn.Close()
	}
}

func chatGPTAdmin(dir, cmd string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("MCP_OAUTH_DIR is not configured")
	}
	conn, err := net.DialTimeout("unix", filepath.Join(dir, "admin.sock"), 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(6 * time.Second))
	if _, err := fmt.Fprintln(conn, cmd); err != nil {
		return err
	}
	s, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	fmt.Print(s)
	return nil
}

func (a *chatGPT) registerClient(id string, c oauthClient) error {
	return a.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(clientsBucket)
		count := 0
		var stale []string
		now := time.Now().Unix()
		if err := b.ForEach(func(k, v []byte) error {
			var old oauthClient
			if err := json.Unmarshal(v, &old); err != nil {
				return err
			}
			if old.LastUsed < now-86400*30 && old.RefreshUntil < now {
				stale = append(stale, string(k))
			} else {
				count++
			}
			return nil
		}); err != nil {
			return err
		}
		if count >= 512 {
			return errCapacity
		}
		for _, key := range stale {
			if err := b.Delete([]byte(key)); err != nil {
				return err
			}
		}
		return saveClient(b, id, c)
	})
}

func saveClient(b *bolt.Bucket, id string, c oauthClient) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return b.Put([]byte(id), data)
}

func (a *chatGPT) client(tx *bolt.Tx, id string) (oauthClient, error) {
	var c oauthClient
	if len(id) > 100 || json.Unmarshal(tx.Bucket(clientsBucket).Get([]byte(id)), &c) != nil || c.Issuer != a.issuer {
		return c, errGrant
	}
	return c, nil
}

func (a *chatGPT) access(token string) (bool, bool) {
	id, _, ok := strings.Cut(strings.TrimPrefix(token, "tqa_"), ".")
	if !ok || !strings.HasPrefix(token, "tqa_") || len(token) > 200 {
		return false, false
	}
	var readOnly bool
	err := a.db.View(func(tx *bolt.Tx) error {
		c, err := a.client(tx, id)
		if err != nil || c.Subject != a.subject || c.AccessUntil <= time.Now().Unix() || !secretMatches(token, c.AccessHash) {
			return errGrant
		}
		readOnly = c.ReadOnly || a.readOnly
		return nil
	})
	return readOnly, err == nil
}
