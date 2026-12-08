package helm_client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestRepositoryCredentialValidation(t *testing.T) {
	basic := func(url string) RepositoryCredential {
		return RepositoryCredential{URL: url, Username: "user", Password: "secret"}
	}
	for _, tc := range []struct {
		name  string
		creds []RepositoryCredential
		want  string
	}{
		{name: "empty URL", creds: []RepositoryCredential{basic("")}, want: "URL must be"},
		{name: "no scheme", creds: []RepositoryCredential{basic("charts.example.test")}, want: "URL must be"},
		{name: "OCI with query", creds: []RepositoryCredential{basic("oci://registry.example.test/org?x=1")}, want: "URL must be"},
		{name: "OCI with certificate", creds: []RepositoryCredential{{URL: "oci://registry.example.test", CertFile: "cert.pem", KeyFile: "key.pem"}}, want: "not supported for OCI"},
		{name: "duplicate OCI registry", creds: []RepositoryCredential{basic("oci://docker.io/team"), basic("oci://registry-1.docker.io/team/")}, want: "duplicates"},
		{name: "no host", creds: []RepositoryCredential{basic("https:///charts")}, want: "URL must be"},
		{name: "wildcard host", creds: []RepositoryCredential{basic("https://*.example.test")}, want: "URL must be"},
		{name: "user information", creds: []RepositoryCredential{basic("https://name@example.test")}, want: "URL must be"},
		{name: "query", creds: []RepositoryCredential{basic("https://example.test/charts?x=1")}, want: "URL must be"},
		{name: "fragment", creds: []RepositoryCredential{basic("https://example.test/charts#x")}, want: "URL must be"},
		{name: "dot segment", creds: []RepositoryCredential{basic("https://example.test/a/../b")}, want: "dot segments"},
		{name: "encoded dot segment", creds: []RepositoryCredential{basic("https://example.test/a/%2e%2e/b")}, want: "dot segments"},
		{name: "username without password", creds: []RepositoryCredential{{URL: "https://example.test", Username: "user"}}, want: "set together"},
		{name: "password without username", creds: []RepositoryCredential{{URL: "https://example.test", Password: "secret"}}, want: "set together"},
		{name: "certificate without key", creds: []RepositoryCredential{{URL: "https://example.test", CertFile: "cert.pem"}}, want: "set together"},
		{name: "no credentials", creds: []RepositoryCredential{{URL: "https://example.test"}}, want: "no credentials"},
		{name: "certificate over HTTP", creds: []RepositoryCredential{{URL: "http://example.test", CertFile: "cert.pem", KeyFile: "key.pem"}}, want: "requires an https URL"},
		{name: "duplicate URL", creds: []RepositoryCredential{basic("https://Example.test/charts/"), basic("https://example.test/charts")}, want: "duplicates"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewClient(WithRepositoryCredentials(tc.creds...)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewClient() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRepositoryCredentialErrorsDoNotLeakSecrets(t *testing.T) {
	_, err := NewClient(WithRepositoryCredentials(RepositoryCredential{URL: "https://user:topsecret@example.test", Username: "user", Password: "topsecret"}))
	if err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("NewClient() error = %v, want an error without the password", err)
	}
}

func TestRepositoryCredentialMatching(t *testing.T) {
	client, err := NewClient(WithRepositoryCredentials(
		RepositoryCredential{URL: "https://git.example.test", Username: "root", Password: "p"},
		RepositoryCredential{URL: "https://git.example.test/projects/1", Username: "project-1", Password: "p"},
		RepositoryCredential{URL: "https://git.example.test/projects/2/", Username: "project-2", Password: "p"},
		RepositoryCredential{URL: "https://charts.example.test/private", Username: "private", Password: "p"},
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		repo string
		want string
	}{
		{repo: "https://git.example.test/projects/1", want: "project-1"},
		{repo: "https://git.example.test/projects/1/", want: "project-1"},
		{repo: "https://git.example.test/projects/1/stable", want: "project-1"},
		{repo: "https://git.example.test/projects/10", want: "root"},
		{repo: "https://git.example.test/projects/2", want: "project-2"},
		{repo: "https://GIT.example.test/other", want: "root"},
		{repo: "https://git.example.test", want: "root"},
		{repo: "http://git.example.test/projects/1"},
		{repo: "https://git.example.test:8443/projects/1"},
		{repo: "https://charts.example.test"},
		{repo: "https://charts.example.test/privateer"},
		{repo: "https://charts.example.test/private/../public"},
		{repo: "https://charts.example.test/private/%2e%2e/public"},
		{repo: "https://public.example.test"},
	} {
		u := httptest.NewRequest(http.MethodGet, tc.repo, http.NoBody).URL
		var got string
		if cred := client.options.repositoryCredentialFor(u); cred != nil {
			got = cred.username
		}
		if got != tc.want {
			t.Errorf("repository %s: credential = %q, want %q", tc.repo, got, tc.want)
		}
	}
}

func TestOCICredentialMatching(t *testing.T) {
	client, err := NewClient(WithRepositoryCredentials(
		RepositoryCredential{URL: "oci://ghcr.io/org-a", Username: "org-a", Password: "p"},
		RepositoryCredential{URL: "oci://GHCR.io/org-b/", Username: "org-b", Password: "p"},
		RepositoryCredential{URL: "oci://docker.io/team", Username: "hub", Password: "p"},
		RepositoryCredential{URL: "oci://registry.example.test:5000", Username: "port", Password: "p"},
		RepositoryCredential{URL: "https://charts.example.test", Username: "http", Password: "p"},
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ref  string
		want string
	}{
		{ref: "ghcr.io/org-a/chart", want: "org-a"},
		{ref: "ghcr.io/org-a/sub/chart:1.0.0", want: "org-a"},
		{ref: "ghcr.io/org-b/chart@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", want: "org-b"},
		{ref: "ghcr.io/org-ab/chart"},
		{ref: "ghcr.io/other/chart"},
		{ref: "docker.io/team/chart", want: "hub"},
		{ref: "registry-1.docker.io/team/chart", want: "hub"},
		{ref: "registry.example.test:5000/chart", want: "port"},
		{ref: "registry.example.test/chart"},
		{ref: "charts.example.test/chart"},
		{ref: "not a reference"},
	} {
		var got string
		if cred := client.options.ociCredentialFor(tc.ref); cred != nil {
			got = cred.username
		}
		if got != tc.want {
			t.Errorf("reference %s: credential = %q, want %q", tc.ref, got, tc.want)
		}
	}
}

func TestHTTPRepositoriesUseTheirOwnCredentials(t *testing.T) {
	archive := testChartArchive(t)
	var (
		mu         sync.Mutex
		publicAuth bool
		serverURL  string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 3)
		if len(parts) < 2 {
			http.NotFound(w, r)
			return
		}
		repo := parts[0] + "/" + parts[1]
		user, password, ok := r.BasicAuth()
		switch repo {
		case "projects/1", "projects/2":
			if want := strings.Replace(repo, "projects/", "user-", 1); !ok || user != want || password != want+"-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		case "public/charts":
			mu.Lock()
			publicAuth = publicAuth || ok || r.Header.Get("Authorization") != ""
			mu.Unlock()
		default:
			http.NotFound(w, r)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/"+repo) {
		case "/index.yaml":
			_, _ = w.Write(createTestIndex(serverURL + "/" + repo))
		case "/charts/test-chart-1.0.0.tgz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	serverURL = server.URL

	client, err := NewClient(WithRepositoryCredentials(
		RepositoryCredential{URL: server.URL + "/projects/1", Username: "user-1", Password: "user-1-secret"},
		RepositoryCredential{URL: server.URL + "/projects/2", Username: "user-2", Password: "user-2-secret"},
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"/projects/1", "/projects/2", "/public/charts"} {
		values, err := client.GetChartValues(context.Background(), server.URL+repo, "test-chart", "1.0.0")
		if err != nil || values != "replicas: 1\n" {
			t.Errorf("repository %s: values = %q, error = %v", repo, values, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if publicAuth {
		t.Error("repository without a credential entry received credentials")
	}
}

func TestLoadRepositoryConfig(t *testing.T) {
	write := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "repositories.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("loads entries with credentials", func(t *testing.T) {
		creds, err := LoadRepositoryConfig(write(t, `apiVersion: ""
repositories:
- name: public
  url: https://public.example.test
  caFile: ""
  insecure_skip_tls_verify: false
  pass_credentials_all: false
- name: private
  url: https://charts.example.test/private
  username: user
  password: secret
- name: mtls
  url: https://mtls.example.test
  certFile: /certs/client.crt
  keyFile: /certs/client.key
- name: registry
  url: oci://registry.example.test/org
  username: robot
  password: token
`))
		if err != nil {
			t.Fatal(err)
		}
		want := []RepositoryCredential{
			{URL: "https://charts.example.test/private", Username: "user", Password: "secret"},
			{URL: "https://mtls.example.test", CertFile: "/certs/client.crt", KeyFile: "/certs/client.key"},
			{URL: "oci://registry.example.test/org", Username: "robot", Password: "token"},
		}
		if len(creds) != len(want) {
			t.Fatalf("loaded %d credentials, want %d", len(creds), len(want))
		}
		for i := range want {
			if creds[i] != want[i] {
				t.Errorf("credential %d = %+v, want %+v", i+1, creds[i], want[i])
			}
		}
	})

	for _, tc := range []struct {
		name, entry, want string
	}{
		{name: "pass_credentials_all", entry: "pass_credentials_all: true", want: "pass_credentials_all is not supported"},
		{name: "caFile", entry: "caFile: /certs/ca.crt", want: "caFile is not supported"},
		{name: "insecure_skip_tls_verify", entry: "insecure_skip_tls_verify: true", want: "insecure_skip_tls_verify is not supported"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			path := write(t, "repositories:\n- name: private\n  url: https://charts.example.test\n  username: user\n  password: secret\n  "+tc.entry+"\n")
			if _, err := LoadRepositoryConfig(path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadRepositoryConfig() error = %v, want %q", err, tc.want)
			}
		})
	}

	t.Run("expands environment variables in each field", func(t *testing.T) {
		t.Setenv("MCP_HELM_TEST_HOST", "charts.example.test")
		t.Setenv("MCP_HELM_TEST_USER", "robot")
		t.Setenv("MCP_HELM_TEST_TOKEN", "line1\n- name: injected\n  url: https://other.example.test\nkey: ${MCP_HELM_TEST_USER}")
		t.Setenv("MCP_HELM_TEST_CERTS", "/certs")
		creds, err := LoadRepositoryConfig(write(t, `repositories:
- name: shared-1
  url: https://${MCP_HELM_TEST_HOST}/one
  username: ${MCP_HELM_TEST_USER}
  password: ${MCP_HELM_TEST_TOKEN}
- name: shared-2
  url: https://${MCP_HELM_TEST_HOST}/two
  username: ${MCP_HELM_TEST_USER}
  password: ${MCP_HELM_TEST_TOKEN}
- name: mtls
  url: https://${MCP_HELM_TEST_HOST}
  certFile: ${MCP_HELM_TEST_CERTS}/client.crt
  keyFile: ${MCP_HELM_TEST_CERTS}/client.key
`))
		if err != nil {
			t.Fatal(err)
		}
		token := "line1\n- name: injected\n  url: https://other.example.test\nkey: ${MCP_HELM_TEST_USER}"
		want := []RepositoryCredential{
			{URL: "https://charts.example.test/one", Username: "robot", Password: token},
			{URL: "https://charts.example.test/two", Username: "robot", Password: token},
			{URL: "https://charts.example.test", CertFile: "/certs/client.crt", KeyFile: "/certs/client.key"},
		}
		if len(creds) != len(want) {
			t.Fatalf("loaded %d credentials, want %d", len(creds), len(want))
		}
		for i := range want {
			if creds[i] != want[i] {
				t.Errorf("credential %d = %+v, want %+v", i+1, creds[i], want[i])
			}
		}
	})

	t.Run("keeps other dollar signs", func(t *testing.T) {
		password := `pa$$word$ecret$NAME${1X}${}$`
		creds, err := LoadRepositoryConfig(write(t, "repositories:\n- name: private\n  url: https://charts.example.test\n  username: user\n  password: '"+password+"'\n"))
		if err != nil {
			t.Fatal(err)
		}
		if len(creds) != 1 || creds[0].Password != password {
			t.Fatalf("credentials = %+v, want password %q unchanged", creds, password)
		}
	})

	t.Run("unset variable", func(t *testing.T) {
		t.Setenv("MCP_HELM_TEST_USER", "topsecret-user")
		path := write(t, "repositories:\n- name: private\n  url: https://charts.example.test\n  username: ${MCP_HELM_TEST_USER}\n  password: ${MCP_HELM_TEST_UNSET_8F3A}\n")
		_, err := LoadRepositoryConfig(path)
		if err == nil || !strings.Contains(err.Error(), "MCP_HELM_TEST_UNSET_8F3A") || !strings.Contains(err.Error(), `"private"`) {
			t.Fatalf("LoadRepositoryConfig() error = %v, want the variable and entry names", err)
		}
		if strings.Contains(err.Error(), "topsecret") {
			t.Fatalf("error contains a variable value: %v", err)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		if _, err := LoadRepositoryConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
			t.Fatal("expected an error for a missing file")
		}
	})
}
