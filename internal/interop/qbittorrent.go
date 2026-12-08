package interop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// ErrNoBinary qbittorrent-nox could not be found.
var ErrNoBinary = errors.New("qbittorrent-nox not found on PATH, see INTEROP_QBITTORRENT_BIN")

// output is a goroutine safe buffer for the process output.
type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) Bytes() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]byte(nil), o.b.Bytes()...)
}

// QBittorrent is a qbittorrent-nox process as a Node, controlled through its web api.
type QBittorrent struct {
	cmd  *exec.Cmd
	out  *output
	dir  string
	port uint16
	web  string
	cli  *http.Client
}

func freePort() (uint16, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return uint16(l.Addr().(*net.TCPAddr).Port), nil
}

// NewQBittorrent starts a fresh qbittorrent-nox (new profile) that saves into, and seeds from, dir.
// dhtnode is configured as its only dht bootstrap node. returns ErrNoBinary when it is not installed.
func NewQBittorrent(ctx context.Context, t testing.TB, dir string, dhtnode *DHTRecorder) (*QBittorrent, error) {
	bin := os.Getenv("INTEROP_QBITTORRENT_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("qbittorrent-nox"); err != nil {
			return nil, ErrNoBinary
		}
	}

	port, err := freePort()
	if err != nil {
		return nil, err
	}
	webport, err := freePort()
	if err != nil {
		return nil, err
	}

	profile, err := os.MkdirTemp("", "interop-qbt-profile-")
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { os.RemoveAll(profile) })

	q := &QBittorrent{
		out:  &output{},
		dir:  dir,
		port: port,
		web:  fmt.Sprintf("http://127.0.0.1:%d", webport),
	}
	jar, _ := cookiejar.New(nil)
	q.cli = &http.Client{Jar: jar, Timeout: 30 * time.Second}

	// not tied to ctx, the process outlives the phase setup and is stopped by Close.
	q.cmd = exec.Command(bin,
		"--confirm-legal-notice",
		"--profile="+profile,
		fmt.Sprintf("--webui-port=%d", webport),
	)
	q.cmd.Stdout = q.out
	q.cmd.Stderr = q.out
	if err := q.cmd.Start(); err != nil {
		return nil, fmt.Errorf("unable to start qbittorrent-nox: %w", err)
	}
	t.Cleanup(func() { q.Close() })

	if err := q.login(ctx); err != nil {
		return nil, fmt.Errorf("unable to log in to qbittorrent: %w\n%s", err, q.out.Bytes())
	}

	prefs, _ := json.Marshal(map[string]any{
		"listen_port":                            port,
		"ssrf_mitigation":                        false, // it refuses the loopback tracker.
		"current_network_interface":              "lo",  // the tracker, proxies and dht recorder are on loopback only.
		"current_interface_address":              "127.0.0.1",
		"upnp":                                   false,
		"random_port":                            false,
		"dht":                                    true,
		"pex":                                    true,
		"lsd":                                    false,
		"encryption":                             2, // plain connections, the proxies only decode plain bittorrent.
		"bittorrent_protocol":                    1, // tcp only.
		"queueing_enabled":                       false,
		"add_trackers_enabled":                   false,
		"dht_bootstrap_nodes":                    dhtnode.Addr.String(),
		"web_ui_clickjacking_protection_enabled": false,
	})
	if _, err := q.post(ctx, "/api/v2/app/setPreferences", url.Values{"json": {string(prefs)}}); err != nil {
		return nil, err
	}
	return q, nil
}

var tempPassword = regexp.MustCompile(`temporary password[^:]*:\s*(\S+)`)

func (q *QBittorrent) login(ctx context.Context) error {
	deadline := time.Now().Add(90 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		time.Sleep(time.Second)
		password := "adminadmin"
		if m := tempPassword.FindSubmatch(q.out.Bytes()); m != nil {
			password = string(m[1])
		}
		body, err := q.post(ctx, "/api/v2/auth/login", url.Values{"username": {"admin"}, "password": {password}})
		// success is a 204 on qbittorrent 5 and "Ok." on older versions, a failed login is "Fails.".
		if err == nil && !strings.Contains(string(body), "Fails") {
			return nil
		}
		last = fmt.Errorf("login: %v %s", err, body)
	}
	return last
}

func (q *QBittorrent) post(ctx context.Context, path string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.web+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return q.do(req)
}

func (q *QBittorrent) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q.web+path, nil)
	if err != nil {
		return nil, err
	}
	return q.do(req)
}

func (q *QBittorrent) do(req *http.Request) ([]byte, error) {
	resp, err := q.cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return body, fmt.Errorf("%s %s: %s", req.Method, req.URL.Path, resp.Status)
	}
	return body, nil
}

func (q *QBittorrent) Name() string { return "qbittorrent" }
func (q *QBittorrent) Dir() string  { return q.dir }

func (q *QBittorrent) Addr() netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), q.port)
}

func (q *QBittorrent) Add(ctx context.Context, fx *Fixture, seeding bool) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile("torrents", fx.Name+".torrent")
	if err != nil {
		return err
	}
	fw.Write(fx.Torrent)
	w.WriteField("savepath", q.dir)
	w.WriteField("autoTMM", "false")
	w.WriteField("paused", "false")
	w.WriteField("skip_checking", "false")
	w.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.web+"/api/v2/torrents/add", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	body, err := q.do(req)
	if err != nil {
		return err
	}
	if strings.Contains(string(body), "Fails") {
		return fmt.Errorf("qbittorrent rejected %s: %s", fx.Name, body)
	}
	return nil
}

func (q *QBittorrent) Complete(ctx context.Context, fx *Fixture) (bool, error) {
	body, err := q.get(ctx, "/api/v2/torrents/info?hashes="+fx.ID.String())
	if err != nil {
		return false, err
	}
	var infos []struct {
		Progress float64 `json:"progress"`
	}
	if err := json.Unmarshal(body, &infos); err != nil || len(infos) == 0 {
		return false, err
	}
	return infos[0].Progress >= 1, nil
}

// Notes the tracker status qBittorrent reports and the peers it sees, verbatim.
func (q *QBittorrent) Notes(ctx context.Context, fx *Fixture) (notes []string) {
	h := fx.ID.String()
	if body, err := q.get(ctx, "/api/v2/torrents/trackers?hash="+h); err == nil {
		notes = append(notes, "trackers: "+compactJSON(body))
	}
	if body, err := q.get(ctx, "/api/v2/sync/torrentPeers?hash="+h+"&rid=0"); err == nil {
		notes = append(notes, "peers: "+compactJSON(body))
	}
	return notes
}

func compactJSON(b []byte) string {
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		return strings.TrimSpace(string(b))
	}
	return out.String()
}

func (q *QBittorrent) Close() error {
	if q.cmd.ProcessState != nil {
		return nil
	}
	q.cmd.Process.Kill()
	q.cmd.Wait()
	return nil
}
