package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

func TestNodesProjectsConditionalWrite(t *testing.T) {
	const list = `{"items":[
		{"node_id":"n1","name":"worker","region":"us-west-1","revision":0},
		{"node_id":"n2","name":"worker","region":"sg","revision":7},
		{"node_id":"n3","name":"old","region":null}
	]}`
	for _, tc := range []struct {
		name, args, putURL string
		revision           int64
		gets               int32
		wantErr            string
	}{
		{"region selects one", "worker ml --region us-west-1", "/v1/nodes/n1/projects?org=acme&region=us-west-1", 0, 1, ""},
		{"stale lookup", "n1 ml", "/v1/nodes/n1/projects?org=acme&region=us-west-1", 0, 1, "nodes list"},
		{"id infers region", "n2 ml", "/v1/nodes/n2/projects?org=acme&region=sg", 7, 1, ""},
		{"ambiguous name", "worker ml", "", 0, 1, "--region"},
		{"old server", "old ml", "", 0, 1, "revision"},
		{"region mismatch", "n1 ml --region sg", "", 0, 1, "no enrolled node"},
		{"empty region", "worker ml --region=", "", 0, 0, "--region"},
		{"negative revision", "worker ml --revision=-1", "", 0, 0, "revision"},
		{"explicit decimal", "n1 ml --revision 010", "/v1/nodes/n1/projects?org=acme", 10, 0, ""},
		{"explicit zero", "worker ml --region sg --revision 0", "/v1/nodes/worker/projects?org=acme&region=sg", 0, 0, "nodes list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets, puts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == "GET" && r.URL.RequestURI() == "/v1/nodes?org=acme":
					gets.Add(1)
					_, _ = io.WriteString(w, list)
				case r.Method == "PUT" && r.URL.RequestURI() == tc.putURL:
					puts.Add(1)
					var body gen.SetNodeProjectsRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Revision == nil || *body.Revision != tc.revision || strings.Join(body.Projects, ",") != "ml" {
						t.Errorf("unexpected write %+v, %v", body, err)
					}
					if tc.wantErr != "" {
						w.Header().Set("Retry-After", "0")
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"error":"conflict","message":"stale revision"}`)
						return
					}
					_, _ = io.WriteString(w, `{"node_id":"n1","projects":["ml"],"revision":8}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			setupCLIEnv(t, server.URL, testAPIKey)
			args := append([]string{"--project", "unrelated", "nodes", "projects", "--org", "acme", "--json"}, strings.Fields(tc.args)...)
			out, _, err := runCLI(t, args...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}
			} else if err != nil || !strings.Contains(out, `"revision"`) {
				t.Fatalf("output %q, err %v", out, err)
			}
			if gets.Load() != tc.gets || (tc.putURL != "" && puts.Load() != 1) {
				t.Errorf("got %d reads and %d writes", gets.Load(), puts.Load())
			}
		})
	}
}

func TestEnrollmentBootstrap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("command targets Linux POSIX shell")
	}
	const ticket = "bbe_placeholder_test_ticket"
	endpoint := "https://cp.example.test/api/'$(touch INJECTED)"
	for _, arch := range []string{"x86_64", "aarch64", "arm64", "unsupported", "download-failure"} {
		t.Run(arch, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, contents string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write("uname", "#!/bin/sh\nprintf '%s\\n' \"$TEST_ARCH\"\n")
			write("curl", `#!/bin/sh
printf '%s\n' "$@" > "$TEST_DIR/curl.args"
cat > "$TEST_DIR/curl.stdin"
if [ "$TEST_ARCH" = download-failure ]; then exit 22; fi
while [ "$#" -gt 0 ]; do
 if [ "$1" = -o ]; then shift; output=$1; fi
 shift
done
printf '%s\n' "$output" > "$TEST_DIR/download.path"
cat > "$output" <<'UPDATER'
#!/bin/sh
printf '%s\n' "$@" > "$TEST_DIR/updater.args"
cat > "$TEST_DIR/updater.stdin"
printf '%s' "${ticket-}" > "$TEST_DIR/updater.env"
UPDATER
`)
			snippet, err := enrollmentBootstrap(endpoint, ticket)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-ax")
			cmd.Dir = dir
			if arch == "download-failure" {
				write("uname", "#!/bin/sh\necho x86_64\n")
			}
			cmd.Stdin = strings.NewReader(snippet)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TEST_DIR="+dir, "TEST_ARCH="+arch, "ticket=inherited")
			output, err := cmd.CombinedOutput()
			if strings.Contains(string(output), ticket) {
				t.Fatal("ticket leaked into shell output")
			}
			if arch == "unsupported" {
				if err == nil {
					t.Fatal("unsupported architecture accepted")
				}
				if _, err := os.Stat(filepath.Join(dir, "curl.args")); !os.IsNotExist(err) {
					t.Fatal("download attempted for unsupported architecture")
				}
				return
			}
			if arch == "download-failure" {
				if err == nil {
					t.Fatal("download failure ignored")
				}
				if _, err := os.Stat(filepath.Join(dir, "updater.args")); !os.IsNotExist(err) {
					t.Fatal("updater executed after failed download")
				}
				return
			}
			if err != nil {
				t.Fatalf("bootstrap failed: %v: %s", err, output)
			}
			read := func(name string) string {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			curlArgs, updaterArgs := read("curl.args"), read("updater.args")
			if strings.Contains(curlArgs, ticket) || strings.Contains(updaterArgs, ticket) || strings.Contains(read("updater.env"), ticket) {
				t.Fatal("ticket leaked into process arguments or environment")
			}
			if read("curl.stdin") != "header = \"Authorization: Bearer "+ticket+"\"\n" {
				t.Fatal("incorrect curl authorization input")
			}
			if read("updater.stdin") != ticket+"\n" {
				t.Fatal("incorrect updater ticket input")
			}
			suffix := "arm64"
			if arch == "x86_64" {
				suffix = "amd64"
			}
			if !strings.Contains(curlArgs, "--proto-redir\n=https\n") {
				t.Fatalf("missing --proto-redir =https in curl args: %q", curlArgs)
			}
			if !strings.Contains(curlArgs, endpoint+"/v1/nodes/assets/bootstrap/bb-node-update-linux-"+suffix+"\n") {
				t.Fatal("incorrect bootstrap asset URL")
			}
			if updaterArgs != "bootstrap\n--control-url\n"+endpoint+"\n--enroll-ticket-stdin\n" {
				t.Fatalf("incorrect updater arguments: %q", updaterArgs)
			}
			if _, err := os.Stat(strings.TrimSpace(read("download.path"))); !os.IsNotExist(err) {
				t.Fatal("temporary bootstrap was not cleaned up")
			}
			if _, err := os.Stat(filepath.Join(dir, "INJECTED")); !os.IsNotExist(err) {
				t.Fatal("endpoint executed shell code")
			}
		})
	}
}

func TestEnrollmentBootstrapRejectsUnsafeResponse(t *testing.T) {
	for _, ticket := range []string{"", "bbe_", "bbe_\"injected", "bbe_foo\nheader", "bbe_$(touch injected)", "bbe_" + strings.Repeat("a", 253)} {
		if _, err := enrollmentBootstrap("https://cp.example.test", ticket); err == nil {
			t.Fatal("invalid ticket accepted")
		}
	}
	for _, endpoint := range []string{"", "file:///tmp/x", "http://cp.example.test", "https://:443", "https://user:password@cp.example.test", "https://cp.example.test?x=1", "https://cp.example.test#fragment", "https://cp.example.test\n"} {
		if _, err := enrollmentBootstrap(endpoint, "bbe_placeholder"); err == nil {
			t.Fatalf("invalid endpoint accepted: %q", endpoint)
		}
	}
	for _, loopback := range []string{"http://127.0.0.1:8080", "http://localhost:8080"} {
		snippet, err := enrollmentBootstrap(loopback, "bbe_placeholder")
		if err != nil {
			t.Fatalf("loopback endpoint %q rejected: %v", loopback, err)
		}
		if strings.Contains(snippet, "--proto-redir") {
			t.Fatalf("loopback HTTP snippet should not force https proto: %s", snippet)
		}
	}
}
