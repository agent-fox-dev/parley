package image_test

import (
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
)

// readyLimit bounds the wait for a started hub container to answer
// GET /readyz with 200.
const readyLimit = 60 * time.Second

func TestHubImage_RunsTheHubOnOneVolume(t *testing.T) {
	engine := engineFor(t)
	ref := buildImage(t, engine, "containers/hub/Dockerfile", "parley-hub")
	vol := volume(t, engine)

	// The container lives across the subtests: the arguments are passed
	// beside it running, and the stop ends it.
	id, base := startHub(t, engine, ref, vol)
	if !t.Run("serves as user 10001 on port 8080 with its config and data on an empty volume", func(t *testing.T) {
		var v struct {
			Version   string `json:"version"`
			Commit    string `json:"commit"`
			BuildTime string `json:"build_time"`
		}
		if err := json.Unmarshal([]byte(get(t, base+"/version")), &v); err != nil {
			t.Fatalf("GET /version: %v", err)
		}
		if v.Version != buildVersion || v.Commit != buildCommit || v.BuildTime != buildTime {
			t.Errorf("GET /version = %+v; want version %q, commit %q, build_time %q", v, buildVersion, buildCommit, buildTime)
		}
		logs := run(t, engine, "logs", id)
		if !strings.Contains(logs.stdout+logs.stderr, "git version checked") {
			t.Errorf("the container's log holds no line 'git version checked':\n%s%s", logs.stdout, logs.stderr)
		}
		if got := must(t, engine, "exec", id, "id", "-u"); got != "10001" {
			t.Errorf("id -u in the container = %q, want 10001", got)
		}
		if got := must(t, engine, "exec", id, "stat", "-c", "%u", "/var/lib/parley/data/parley.db"); got != "10001" {
			t.Errorf("the owner of data/parley.db on the volume = %q, want 10001", got)
		}
	}) {
		return
	}

	t.Run("passes its arguments to parleyd and ships parley with the same build", func(t *testing.T) {
		if r := run(t, engine, "run", "--rm", "-v", vol+":/var/lib/parley", ref, "backup", "/var/lib/parley/snapshot"); r.code != 0 {
			t.Fatalf("backup /var/lib/parley/snapshot: exit code %d\n%s%s", r.code, r.stdout, r.stderr)
		}
		got := strings.Fields(must(t, engine, "exec", id, "ls", "/var/lib/parley/snapshot"))
		slices.Sort(got)
		if want := []string{"analytics.db", "parley.db", "workspaces"}; !slices.Equal(got, want) {
			t.Errorf("the snapshot holds %q, want %q", got, want)
		}

		help := run(t, engine, "run", "--rm", ref, "--help")
		if help.code != 0 || !strings.Contains(help.stdout, "backup") {
			t.Errorf("--help: exit code %d, output %q; want 0 and parleyd's usage", help.code, help.stdout)
		}

		version := run(t, engine, "run", "--rm", "--entrypoint", "parley", ref, "version")
		if version.code != 0 {
			t.Fatalf("parley version: exit code %d\n%s%s", version.code, version.stdout, version.stderr)
		}
		var doc struct {
			CLI struct {
				Version string `json:"version"`
			} `json:"cli"`
		}
		if err := json.Unmarshal([]byte(version.stdout), &doc); err != nil || doc.CLI.Version != buildVersion {
			t.Errorf("parley version printed %q (%v); want cli.version %q", version.stdout, err, buildVersion)
		}
	})

	t.Run("holds a parleyd built with cgo and the outline's grammars beside a parley built without", func(t *testing.T) {
		dir := t.TempDir()
		settings := func(program string) (cgo string, grammars int) {
			t.Helper()
			bin := filepath.Join(dir, program)
			must(t, engine, "cp", id+":/usr/local/bin/"+program, bin)
			info, err := buildinfo.ReadFile(bin)
			if err != nil {
				t.Fatalf("the build information of the image's %s: %v", program, err)
			}
			for _, s := range info.Settings {
				if s.Key == "CGO_ENABLED" {
					cgo = s.Value
				}
			}
			for _, dep := range info.Deps {
				if strings.Contains(dep.Path, "/tree-sitter-") {
					grammars++
				}
			}
			return cgo, grammars
		}
		// One grammar module for each of the fourteen languages other than Go.
		if cgo, grammars := settings("parleyd"); cgo != "1" || grammars != 14 {
			t.Errorf("parleyd: CGO_ENABLED=%s with %d grammar modules; want 1 and the 14 grammars of the outline", cgo, grammars)
		}
		if cgo, grammars := settings("parley"); cgo != "0" || grammars != 0 {
			t.Errorf("parley: CGO_ENABLED=%s with %d grammar modules; want 0 and none", cgo, grammars)
		}
	})

	t.Run("stops on the engine's stop signal and starts again on the same volume", func(t *testing.T) {
		start := time.Now()
		must(t, engine, "stop", "-t", "40", id)
		if took := time.Since(start); took >= 30*time.Second {
			t.Errorf("the container ended %s after the stop request, want less than 30s", took.Round(time.Millisecond))
		}
		if got := must(t, engine, "inspect", "-f", "{{.State.ExitCode}}", id); got != "0" {
			t.Errorf("the container's exit code = %s, want 0", got)
		}
		startHub(t, engine, ref, vol)
	})
}

// hostName is the name a hub container reaches this machine by, where the
// test serves an origin and an identity provider: a name the certificate of
// an httptest server vouches for.
const hostName = "origin.example.com"

func TestHubImage_OutlinesAFileOfAWorkspaceClonedFromAnOrigin(t *testing.T) {
	engine := engineFor(t)
	ref := buildImage(t, engine, "containers/hub/Dockerfile", "parley-hub")
	vol := volume(t, engine)

	// The origin holds one Python file. The container reaches it on every
	// address of this machine, under hostName.
	origin := gitrepotest.NewOrigin(t)
	head := gitrepotest.Commit(t, origin.Dir(), "add a.py", map[string]string{"a.py": "def greet(name):\n    return 'hello ' + name\n"})
	gitrepotest.SetRef(t, origin.Dir(), "refs/heads/main", head)
	origin.Publish()
	files := serveToContainers(t, http.StripPrefix("/origin.git", http.FileServer(http.Dir(origin.Dir()))), true)

	// The identity provider signs one user in, whatever the code.
	idp := http.NewServeMux()
	idp.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"token","token_type":"bearer"}`)
	})
	idp.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":1001,"login":"dev","name":"dev","email":"dev@example.test"}`)
	})
	provider := serveToContainers(t, idp, false)

	// The configuration and the origin's certificate are on the volume
	// before the hub starts.
	config := fmt.Sprintf("[[oauth.providers]]\nname = \"github\"\nclient_id = \"image\"\nclient_secret = \"image\"\ntoken_url = %q\nuserinfo_url = %q\n",
		provider.url+"/token", provider.url+"/user")
	must(t, engine, "run", "--rm", "-v", vol+":/var/lib/parley", "-e", "CONFIG="+config, "-e", "CA="+files.ca,
		"--entrypoint", "sh", ref, "-c",
		`printf %s "$CONFIG" > /var/lib/parley/config/config.toml && printf %s "$CA" > /var/lib/parley/config/origin-ca.pem`)
	id, base := startHub(t, engine, ref, vol,
		"--add-host", hostName+":host-gateway", "-e", "GIT_SSL_CAINFO=/var/lib/parley/config/origin-ca.pem")
	t.Cleanup(func() {
		if t.Failed() {
			logs := run(t, engine, "logs", id)
			t.Logf("the container's log:\n%s%s", logs.stdout, logs.stderr)
		}
	})

	status, body := call(t, http.MethodPost, base+"/api/v1/auth/callback", "",
		`{"provider":"github","code":"code","redirect_uri":"http://127.0.0.1/callback"}`)
	var signedIn struct {
		APIKey struct {
			Key string `json:"key"`
		} `json:"api_key"`
	}
	if err := json.Unmarshal(body, &signedIn); status != http.StatusOK || err != nil || signedIn.APIKey.Key == "" {
		t.Fatalf("sign in = %d %s (%v), want 200 with an API key", status, body, err)
	}
	key := signedIn.APIKey.Key

	gitURL := files.url + "/origin.git"
	if status, body := call(t, http.MethodPost, base+"/api/v1/workspaces", key, fmt.Sprintf(`{"slug":"outlined","git_url":%q}`, gitURL)); status != http.StatusCreated {
		t.Fatalf("create a workspace from %s = %d %s, want 201", gitURL, status, body)
	}
	deadline := time.Now().Add(readyLimit)
	for {
		_, body := call(t, http.MethodGet, base+"/api/v1/workspaces/outlined", key, "")
		var ws struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(body, &ws)
		if ws.Status == "ready" {
			break
		}
		if ws.Status == "failed" || time.Now().After(deadline) {
			t.Fatalf("the workspace is not ready within %s: %s", readyLimit, body)
		}
		time.Sleep(250 * time.Millisecond)
	}

	status, body = call(t, http.MethodGet, base+"/api/v1/workspaces/outlined/scm/outline?path=a.py", key, "")
	var outline struct {
		Language     string `json:"language"`
		Supported    bool   `json:"supported"`
		Declarations []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"declarations"`
	}
	if err := json.Unmarshal(body, &outline); status != http.StatusOK || err != nil {
		t.Fatalf("GET …/scm/outline?path=a.py = %d %s (%v), want 200", status, body, err)
	}
	if !outline.Supported || outline.Language != "Python" || len(outline.Declarations) != 1 ||
		outline.Declarations[0].Kind != "func" || outline.Declarations[0].Name != "greet" {
		t.Errorf("the outline of a.py = %s; want supported, Python and the one function greet", body)
	}
}

// served is a server of the test that a container reaches under hostName.
type served struct {
	// url is the server's URL for a container; ca is its certificate, PEM
	// encoded, when it serves TLS.
	url, ca string
}

// serveToContainers serves handler on every address of this machine, since
// a container does not reach its loopback address, until t ends: over TLS
// with a certificate for hostName when secure, in clear otherwise.
func serveToContainers(t *testing.T, handler http.Handler, secure bool) served {
	t.Helper()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	_ = srv.Listener.Close()
	srv.Listener = ln
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	s := served{url: "http://" + net.JoinHostPort(hostName, port)}
	if secure {
		srv.StartTLS()
		s.url = "https://" + net.JoinHostPort(hostName, port)
		s.ca = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return s
}

// call sends method url with credential as the bearer credential ("" for
// none) and the JSON body ("" for none), and returns the answer's status
// and body.
func call(t *testing.T, method, url, credential, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp.StatusCode, answer
}

// startHub starts a hub container from ref with no arguments and vol at
// /var/lib/parley, port 8080 published on a free loopback port and the
// engine's options added, waits until it answers GET /readyz with 200, and
// returns its id and base URL. The container is removed when t ends.
func startHub(t *testing.T, engine, ref, vol string, options ...string) (id, base string) {
	t.Helper()
	args := append([]string{"run", "-d", "-p", "127.0.0.1::8080", "-v", vol + ":/var/lib/parley"}, options...)
	id = must(t, engine, append(args, ref)...)
	t.Cleanup(func() { run(t, engine, "rm", "-f", id) })

	// The engine prints one line per published address.
	published, _, _ := strings.Cut(must(t, engine, "port", id, "8080"), "\n")
	host, port, err := net.SplitHostPort(strings.TrimSpace(published))
	if err != nil {
		t.Fatalf("%s port %s 8080 = %q: %v", engine, id, published, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	base = "http://" + net.JoinHostPort(host, port)

	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(readyLimit)
	for {
		resp, err := client.Get(base + "/readyz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return id, base
			}
		}
		if time.Now().After(deadline) {
			logs := run(t, engine, "logs", id)
			t.Fatalf("GET /readyz did not answer 200 within %s (last: %v)\n%s%s", readyLimit, err, logs.stdout, logs.stderr)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// get answers the body of a GET of url that answers 200.
func get(t *testing.T, url string) string {
	t.Helper()
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, %v\n%s", url, resp.StatusCode, err, body)
	}
	return string(body)
}
