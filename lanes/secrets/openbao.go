package secrets

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
)

// A secret can also come from OpenBao, the fleet's store for machine secrets. git lists each in
// nodes/<node>/secrets/openbao: the store's address, the sealed AppRole login the node uses, and one line for each
// podman secret, with the path it is read from under the KV store `secret/` and the field it is:
//
//	address https://openbao.example
//	login   openbao-approle
//	radarr-api-key  radarr/api  api_key
//
// The login is a sealed secret of this node, {"role_id": "...", "secret_id": "..."}: secret zero, as the node needs it
// before it can reach the store. It is used only to log in, never loaded as a podman secret. A name comes from
// OpenBao or from a seal, never both.
//
// A name <account>/<name> is the podman secret <name> in that account's rootless podman, its consumers the account's
// Quadlets (scope.go); the node reads it with its own login, so an account needs none:
//
//	assembly/fireworks-api-key  fireworks/api  api_key
//
// A name <secret>:<key> is one key of a Kubernetes Secret document: the lines that share <secret> make the podman secret
// <secret>, a document with each key's value, which a .kube's YAML reads by secretKeyRef (kube play takes a podman
// secret as a Secret document, never a bare value). Each value is read from its own path, so nothing is copied. The
// document is written the same way each time, so an unchanged one is left alone; one key that cannot be read leaves
// the whole document as it is:
//
//	landl-dash:SHOPIFY_STORE  shopify/admin  store
//
// A name secrets/files lists is delivered as those files, as a sealed one is (files.go), and not as a podman secret.
//
// Each tick logs in, reads every path, and compares each value with the podman secret: one that differs is loaded and
// its consumers restarted, as a sealed one is. A store that cannot be reached, or a path that cannot be read, fails as
// one change and leaves the podman secrets as they are: a node keeps running on the values it has while the store is
// down. The token is revoked at the end of the plan; the values are in hand by then.

var baoPath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)

// secretKey is a key of a Kubernetes Secret's data.
var secretKey = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

// baoEntry is one secret read from OpenBao.
type baoEntry struct {
	name    string // as git names it: the podman secret, or <account>/<podman secret>, with :<key> for a document's key
	path    string // under secret/
	field   string // the key in that secret
	account string // "" for root's podman
	secret  string // the podman secret's name, in its podman
	key     string // its key in the podman secret's Secret document; "" for a podman secret that is the value alone
}

// podman is the podman secret e loads, as git names it: <account>/<name> or <name>, with no key.
func (e baoEntry) podman() string {
	if name, _, ok := strings.Cut(e.name, ":"); ok {
		return name
	}
	return e.name
}

// baoDecl is a node's secrets/openbao.
type baoDecl struct {
	addr    string
	login   string // the sealed name of the AppRole login
	entries []baoEntry
}

// Bao is the node's OpenBao list in git, checked: an address, a login sealed for this node, and each name once, sealed
// nowhere. A missing list is none.
func Bao(src engine.Source) (*baoDecl, error) {
	dir := filepath.Join(src.Checkout, "nodes", src.Node, "secrets")
	f, err := os.Open(filepath.Join(dir, "openbao"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sealed := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, "sealed", name+".sops"))
		return err == nil
	}
	d := &baoDecl{}
	seen := map[string]bool{}
	kind := map[string]bool{} // a podman secret's: true when it is a document of keys
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
			continue
		case len(fields) == 2 && fields[0] == "address":
			if !strings.HasPrefix(fields[1], "https://") {
				return nil, fmt.Errorf("secrets/openbao: the address %s is not https://", fields[1])
			}
			d.addr = strings.TrimSuffix(fields[1], "/")
		case len(fields) == 2 && fields[0] == "login":
			if !secretName.MatchString(fields[1]) || !sealed(fields[1]) {
				return nil, fmt.Errorf("secrets/openbao: the login %s is not sealed for this node", fields[1])
			}
			d.login = fields[1]
		case len(fields) == 3:
			e := baoEntry{name: fields[0], path: fields[1], field: fields[2]}
			e.secret = e.podman()
			if _, key, ok := strings.Cut(e.name, ":"); ok {
				if !secretKey.MatchString(key) {
					return nil, fmt.Errorf("secrets/openbao: %q is not <secret>:<key>, a key of a Secret's data", e.name)
				}
				e.key = key
			}
			if acct, secret, ok := strings.Cut(e.secret, "/"); ok {
				if !accountName.MatchString(acct) || acct == "root" {
					return nil, fmt.Errorf("secrets/openbao: %q is not <account>/<name>", e.name)
				}
				e.account, e.secret = acct, secret
			}
			if !secretName.MatchString(e.secret) {
				return nil, fmt.Errorf("secrets/openbao: %q is not a secret name", e.name)
			}
			if !baoPath.MatchString(e.path) || strings.Contains("/"+e.path+"/", "/../") || strings.Contains("/"+e.path+"/", "/./") {
				return nil, fmt.Errorf("secrets/openbao: %s is not a clean path under secret/", e.path)
			}
			if e.account == "" && sealed(e.podman()) {
				return nil, fmt.Errorf("secrets/openbao: %s is also sealed; a secret comes from one place", e.podman())
			}
			if seen[e.name] {
				return nil, fmt.Errorf("secrets/openbao: %s is named twice", e.name)
			}
			if k, ok := kind[e.podman()]; ok && k != (e.key != "") {
				return nil, fmt.Errorf("secrets/openbao: %s is both a value and a document of keys", e.podman())
			}
			seen[e.name] = true
			kind[e.podman()] = e.key != ""
			d.entries = append(d.entries, e)
		default:
			return nil, fmt.Errorf("secrets/openbao: %q is not address <url>, login <sealed name> or [<account>/]<name>[:<key>] <path> <field>", strings.TrimSpace(line))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if d.addr == "" || d.login == "" {
		return nil, fmt.Errorf("secrets/openbao: needs an address line and a login line")
	}
	return d, nil
}

// CheckBao proves the list with no node, for CI.
func CheckBao(src engine.Source) (int, error) {
	d, err := Bao(src)
	if d == nil {
		return 0, err
	}
	return len(d.entries), err
}

// bao is a client of one OpenBao, logged in with a token. Its errors say what failed, never a value or the token.
type bao struct {
	addr   string
	token  string
	client *http.Client
}

func (b *bao) call(ctx context.Context, method, path string, body any) (map[string]any, error) {
	var in io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		in = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.addr+"/v1/"+path, in)
	if err != nil {
		return nil, err
	}
	if b.token != "" {
		req.Header.Set("X-Vault-Token", b.token)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		// the error holds the URL, which holds no secret
		return nil, fmt.Errorf("openbao %s: cannot be reached: %v", path, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, fmt.Errorf("openbao %s: %s, not JSON", path, resp.Status)
		}
	}
	if resp.StatusCode >= 300 {
		// OpenBao's errors name the problem ("permission denied"), never a value
		return nil, fmt.Errorf("openbao %s: %s %v", path, resp.Status, out["errors"])
	}
	return out, nil
}

// login trades the AppRole login for a token.
func (b *bao) login(ctx context.Context, cred []byte) error {
	var c struct {
		RoleID   string `json:"role_id"`
		SecretID string `json:"secret_id"`
	}
	if err := json.Unmarshal(cred, &c); err != nil || c.RoleID == "" || c.SecretID == "" {
		return fmt.Errorf("the login is not {\"role_id\": ..., \"secret_id\": ...}")
	}
	out, err := b.call(ctx, http.MethodPost, "auth/approle/login", map[string]string{"role_id": c.RoleID, "secret_id": c.SecretID})
	if err != nil {
		return err
	}
	auth, _ := out["auth"].(map[string]any)
	token, _ := auth["client_token"].(string)
	if token == "" {
		return fmt.Errorf("openbao auth/approle/login: no token in the answer")
	}
	b.token = token
	return nil
}

// read is one field of the KV secret at path: a string, as podman takes it.
func (b *bao) read(ctx context.Context, path, field string) ([]byte, error) {
	out, err := b.call(ctx, http.MethodGet, "secret/data/"+path, nil)
	if err != nil {
		return nil, err
	}
	data, _ := out["data"].(map[string]any)
	fields, _ := data["data"].(map[string]any)
	v, ok := fields[field].(string)
	if !ok {
		return nil, fmt.Errorf("openbao secret/%s has no string field %s", path, field)
	}
	return []byte(v), nil
}

// revoke ends the token. A token that outlives it expires on its own, so a failure is ignored.
func (b *bao) revoke(ctx context.Context) {
	if b.token != "" {
		_, _ = b.call(ctx, http.MethodPost, "auth/token/revoke-self", nil)
		b.token = ""
	}
}

// readBao logs in and reads each listed secret: its value by the name git gives it, and a failed change for each one
// that could not be read. cred is the opened login. The token is revoked before it returns.
func (l Lane) readBao(ctx context.Context, d *baoDecl, cred []byte) (map[string][]byte, []engine.Change) {
	client := l.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	b := &bao{addr: d.addr, client: client}
	if err := b.login(ctx, cred); err != nil {
		return nil, []engine.Change{&baoFailed{thing: "openbao", err: err}}
	}
	defer b.revoke(ctx)
	values := map[string][]byte{}
	var failed []engine.Change
	for _, e := range d.entries {
		v, err := b.read(ctx, e.path, e.field)
		if err != nil {
			failed = append(failed, &baoFailed{thing: e.name, err: err})
			continue
		}
		values[e.name] = v
	}
	return values, failed
}

// document is the Kubernetes Secret named secret, with each key's value: what kube play reads by secretKeyRef. Its JSON is
// the same for the same values (keys sorted), so a value that has not changed makes the same document.
func document(secret string, values map[string][]byte) []byte {
	data := map[string]string{}
	for k, v := range values {
		data[k] = base64.StdEncoding.EncodeToString(v)
	}
	doc, _ := json.Marshal(struct {
		APIVersion string            `json:"apiVersion"`
		Kind       string            `json:"kind"`
		Metadata   map[string]string `json:"metadata"`
		Data       map[string]string `json:"data"`
	}{"v1", "Secret", map[string]string{"name": secret}, data})
	return doc
}

// planBao is the change that loads value as e's podman secret, or nil when the podman secret is value already or its
// account is not on the node yet.
func (l Lane) planBao(ctx context.Context, e baoEntry, value []byte) (engine.Change, error) {
	p := l.root()
	if e.account != "" {
		in, ok, err := l.in(ctx, e.account)
		if err != nil || !ok {
			return nil, err
		}
		p = in
	}
	if have, ok := p.current(ctx, e.secret); ok && bytes.Equal(have, value) {
		return nil, nil
	}
	return &baoChange{p: p, name: e.name, secret: e.secret, value: value}, nil
}

// baoChange loads a value read from OpenBao as a podman secret, and restarts its consumers.
type baoChange struct {
	p      pod
	name   string // as git names it
	secret string // in p
	value  []byte
}

func (c *baoChange) Thing() string { return c.name }
func (c *baoChange) Owned() bool   { return true }

func (c *baoChange) Fix(ctx context.Context) (engine.Undo, error) {
	before, had := c.p.current(ctx, c.secret)
	undo := func(ctx context.Context) error {
		if had {
			if err := c.p.load(ctx, c.secret, before); err != nil {
				return err
			}
		} else {
			c.p.remove(ctx, c.secret)
		}
		return c.p.restart(ctx, c.secret)
	}
	return undo, c.p.load(ctx, c.secret, c.value)
}

func (c *baoChange) Healthy(ctx context.Context) error { return c.p.settle(ctx, c.secret) }

// baoFailed is a secret the tick could not read from OpenBao: it fails, and the podman secret stays as it is.
type baoFailed struct {
	thing string
	err   error
}

func (c *baoFailed) Thing() string                            { return c.thing }
func (c *baoFailed) Owned() bool                              { return true }
func (c *baoFailed) Fix(context.Context) (engine.Undo, error) { return nil, c.err }
func (c *baoFailed) Healthy(context.Context) error            { return nil }
