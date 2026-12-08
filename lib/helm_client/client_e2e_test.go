package helm_client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"

	"helm.sh/helm/v4/pkg/chart/loader"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/registry"
)

// End-to-end auth matrix: every combination of repository type (HTTP / OCI) and
// access (anonymous / basic-auth-required) is exercised against a real
// in-process server, through the same code paths the MCP tools use.
//
// Each cell drives two distinct code paths:
//   - the index/tags path  (ListChartVersions)
//   - the chart-binary path (GetChartValues -> loadChart* -> download/pull)
//
// The HTTP + auth-required cell is the regression guard for the report in
// report.md: the index download is authenticated (getRepo forwards credentials
// onto the repo.Entry) but the subsequent .tgz download in loadChartFromHTTP
// was sent anonymously, so a private repo returns 404/401 only on the binary
// fetch while listing versions still works.

const (
	matrixUser    = "matrix-user"
	matrixPass    = "matrix-pass"
	matrixChart   = "test-chart"
	matrixVersion = "1.0.0"
	matrixMarker  = "hello-from-matrix"
)

// buildMatrixChartTGZ writes a minimal chart to disk and packages it with
// Helm's own loader/saver, producing a real chart archive usable both for HTTP
// serving and OCI seeding (so the parsing on the read side is genuine).
func buildMatrixChartTGZ(t *testing.T) []byte {
	t.Helper()

	chartDir := filepath.Join(t.TempDir(), matrixChart)
	if err := os.MkdirAll(filepath.Join(chartDir, "templates"), 0o755); err != nil {
		t.Fatalf("mkdir chart dir: %v", err)
	}

	files := map[string]string{
		"Chart.yaml": "apiVersion: v2\nname: " + matrixChart + "\nversion: " + matrixVersion +
			"\nappVersion: \"1.0\"\ndescription: matrix test chart\n",
		"values.yaml": "replicaCount: 1\nmessage: " + matrixMarker + "\n",
		"templates/configmap.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n" +
			"  name: {{ .Release.Name }}-cm\ndata:\n  message: {{ .Values.message | quote }}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(chartDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	loaded, err := loader.LoadDir(chartDir)
	if err != nil {
		t.Fatalf("load chart dir: %v", err)
	}
	chart, ok := loaded.(*chartv2.Chart)
	if !ok {
		t.Fatalf("expected *chartv2.Chart, got %T", loaded)
	}

	tgzPath, err := chartutil.Save(chart, t.TempDir())
	if err != nil {
		t.Fatalf("save chart: %v", err)
	}
	data, err := os.ReadFile(tgzPath)
	if err != nil {
		t.Fatalf("read chart tgz: %v", err)
	}
	return data
}

// httpRepoRecorder captures whether the chart .tgz was fetched and whether that
// fetch carried valid credentials. The credential flag is the smoking gun for
// the reported bug: with the bug present the .tgz arrives unauthenticated.
type httpRepoRecorder struct {
	mu        sync.Mutex
	tgzHit    bool
	tgzAuthed bool
}

// startHTTPChartRepo serves index.yaml and the chart .tgz, optionally behind
// HTTP basic auth, and records how the .tgz was requested.
func startHTTPChartRepo(t *testing.T, requireAuth bool, tgz []byte) (string, *httpRepoRecorder) {
	t.Helper()

	rec := &httpRepoRecorder{}
	tgzPath := "/charts/" + matrixChart + "-" + matrixVersion + ".tgz"

	var serverURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		authed := ok && u == matrixUser && p == matrixPass

		if requireAuth && !authed {
			w.Header().Set("WWW-Authenticate", `Basic realm="charts"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = w.Write(createTestIndex(serverURL))
		case tgzPath:
			rec.mu.Lock()
			rec.tgzHit = true
			rec.tgzAuthed = authed
			rec.mu.Unlock()
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tgz)
		default:
			http.NotFound(w, r)
		}
	})

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	serverURL = server.URL
	return server.URL, rec
}

// ociArtifact is a single Helm chart packaged as an OCI artifact (config +
// chart layer + manifest), addressable by digest and by tag. It is everything a
// minimal in-process registry needs to answer a chart pull and a tag list.
type ociArtifact struct {
	repoName     string // path component of the reference, e.g. "charts/test-chart"
	tag          string
	manifestDgst digest.Digest
	blobs        map[digest.Digest][]byte
}

// buildOCIArtifact assembles the OCI blobs for the chart using Helm's chart
// media types, mirroring what `helm push` would store, without pulling in a
// full registry server implementation.
func buildOCIArtifact(t *testing.T, repoName, tag string, tgz []byte) *ociArtifact {
	t.Helper()

	art := &ociArtifact{repoName: repoName, tag: tag, blobs: map[digest.Digest][]byte{}}
	add := func(mediaType string, data []byte) ocispec.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, data)
		art.blobs[desc.Digest] = data
		return desc
	}

	configDesc := add(registry.ConfigMediaType,
		[]byte(`{"name":"`+matrixChart+`","version":"`+matrixVersion+`"}`))
	layerDesc := add(registry.ChartLayerMediaType, tgz)

	manifestBytes, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		t.Fatalf("marshal OCI manifest: %v", err)
	}
	art.manifestDgst = add(ocispec.MediaTypeImageManifest, manifestBytes).Digest
	return art
}

// ServeHTTP implements the read subset of the OCI distribution spec that Helm's
// registry client exercises for Tags() and Pull(): the API-version probe, the
// tag list, manifest fetch by tag or digest, and blob fetch by digest.
func (a *ociArtifact) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch p := r.URL.Path; {
	case p == "/v2/" || p == "/v2":
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		w.WriteHeader(http.StatusOK)

	case p == "/v2/"+a.repoName+"/tags/list":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"name": a.repoName, "tags": []string{a.tag}})

	case strings.HasPrefix(p, "/v2/"+a.repoName+"/manifests/"):
		ref := strings.TrimPrefix(p, "/v2/"+a.repoName+"/manifests/")
		dgst := a.manifestDgst
		if ref != a.tag && ref != a.manifestDgst.String() {
			http.Error(w, "manifest unknown", http.StatusNotFound)
			return
		}
		a.writeBlob(w, r, dgst, ocispec.MediaTypeImageManifest)

	case strings.HasPrefix(p, "/v2/"+a.repoName+"/blobs/"):
		ref := strings.TrimPrefix(p, "/v2/"+a.repoName+"/blobs/")
		a.writeBlob(w, r, digest.Digest(ref), "application/octet-stream")

	default:
		http.NotFound(w, r)
	}
}

func (a *ociArtifact) writeBlob(w http.ResponseWriter, r *http.Request, dgst digest.Digest, mediaType string) {
	data, ok := a.blobs[dgst]
	if !ok {
		http.Error(w, "blob unknown", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Docker-Content-Digest", dgst.String())
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(data)
}

// startOCIRegistry stands up an in-process OCI registry serving a single chart
// and returns its host:port. A non-empty user enables basic auth requiring
// exactly that user/pass (and rejecting anything else).
func startOCIRegistry(t *testing.T, user, pass string, tgz []byte) string {
	t.Helper()

	var handler http.Handler = buildOCIArtifact(t, "charts/"+matrixChart, matrixVersion, tgz)
	if user != "" {
		handler = requireBasicAuth(user, pass, handler)
	}

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// requireBasicAuth gates a handler behind static basic auth, issuing a Basic
// challenge so the ORAS-based registry client retries with credentials.
func requireBasicAuth(user, pass string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func TestRepositoryAuthMatrix(t *testing.T) {
	tgz := buildMatrixChartTGZ(t)

	cases := []struct {
		name string
		oci  bool
		auth bool
	}{
		{name: "HTTP_Anonymous", oci: false, auth: false},
		{name: "HTTP_AuthRequired", oci: false, auth: true},
		{name: "OCI_Anonymous", oci: true, auth: false},
		{name: "OCI_AuthRequired", oci: true, auth: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				repoURL    string
				origin     string
				chartName  string
				clientOpts []ClientOption
				httpRec    *httpRepoRecorder
			)

			if tc.oci {
				user, pass := "", ""
				if tc.auth {
					user, pass = matrixUser, matrixPass
				}
				host := startOCIRegistry(t, user, pass, tgz)
				origin = "oci://" + host
				repoURL = origin + "/charts/" + matrixChart
				chartName = "" // chart name is extracted from the OCI URL
				clientOpts = append(clientOpts, WithPlainHTTP(true))
			} else {
				url, rec := startHTTPChartRepo(t, tc.auth, tgz)
				repoURL, origin, httpRec = url, url, rec
				chartName = matrixChart
			}
			if tc.auth && tc.oci {
				credential := base64.StdEncoding.EncodeToString([]byte(matrixUser + ":" + matrixPass))
				cfg := writeDockerConfigRaw(t, map[string]any{"auths": map[string]any{
					strings.TrimPrefix(origin, "oci://"): map[string]string{"auth": credential},
				}})
				clientOpts = append(clientOpts, WithCredentialsFile(cfg))
			} else if tc.auth {
				clientOpts = append(clientOpts, WithRepositoryCredentials(RepositoryCredential{URL: repoURL, Username: matrixUser, Password: matrixPass}))
			}

			client, err := NewClient(clientOpts...)
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}

			// 1) Index / tags path.
			versions, err := client.ListChartVersions(context.Background(), repoURL, chartName)
			if err != nil {
				t.Fatalf("ListChartVersions() error = %v", err)
			}
			if !slices.Contains(versions, matrixVersion) {
				t.Fatalf("expected version %q in %v", matrixVersion, versions)
			}

			// 2) Chart-binary download / OCI pull path. This is where the
			//    reported bug bites for HTTP + auth: the index succeeded above,
			//    but the .tgz fetch is performed without credentials.
			values, err := client.GetChartValues(context.Background(), repoURL, chartName, matrixVersion)
			if err != nil {
				t.Fatalf("GetChartValues() error = %v", err)
			}
			if !strings.Contains(values, matrixMarker) {
				t.Errorf("expected chart values to contain %q, got: %q", matrixMarker, values)
			}

			// For the HTTP + auth cell, assert the .tgz fetch actually carried
			// credentials. This pins the exact regression from report.md.
			if !tc.oci && tc.auth {
				httpRec.mu.Lock()
				defer httpRec.mu.Unlock()
				if !httpRec.tgzHit {
					t.Fatal("chart .tgz was never requested")
				}
				if !httpRec.tgzAuthed {
					t.Error("chart .tgz download was sent without credentials (loadChartFromHTTP dropped auth)")
				}
			}
		})
	}
}

// TestOCICredentialsStayOnListedRegistries checks that a registry listed in
// the credentials file uses its own identity, and that a registry the file does
// not list receives no credentials.
func TestOCICredentialsStayOnListedRegistries(t *testing.T) {
	tgz := buildMatrixChartTGZ(t)
	// writeDockerConfig stores the fixed pair "user:pass".
	coveredHost := startOCIRegistry(t, "user", "pass", tgz)
	artifact := requireBasicAuth("user", "pass", buildOCIArtifact(t, "charts/"+matrixChart, matrixVersion, tgz))
	var mu sync.Mutex
	var unlistedAuth bool
	unlisted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		unlistedAuth = unlistedAuth || r.Header.Get("Authorization") != ""
		mu.Unlock()
		artifact.ServeHTTP(w, r)
	}))
	t.Cleanup(unlisted.Close)
	unlistedHost := strings.TrimPrefix(unlisted.URL, "http://")

	client, err := NewClient(WithCredentialsFile(writeDockerConfig(t, coveredHost)), WithPlainHTTP(true))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	repoURL := "oci://" + coveredHost + "/charts/" + matrixChart
	values, err := client.GetChartValues(context.Background(), repoURL, "", matrixVersion)
	if err != nil || !strings.Contains(values, matrixMarker) {
		t.Fatalf("listed registry: values = %q, error = %v", values, err)
	}

	if _, err := client.ListChartVersions(context.Background(), "oci://"+unlistedHost+"/charts/"+matrixChart, ""); err == nil {
		t.Error("unlisted registry accepted a request without credentials")
	}
	mu.Lock()
	defer mu.Unlock()
	if unlistedAuth {
		t.Error("unlisted registry received credentials")
	}
}

// authRecorder reports whether any request reached next with an Authorization header.
type authRecorder struct {
	mu   sync.Mutex
	seen bool
	next http.Handler
}

func (a *authRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.seen = a.seen || r.Header.Get("Authorization") != ""
	a.mu.Unlock()
	a.next.ServeHTTP(w, r)
}

func (a *authRecorder) sawAuth() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seen
}

func TestOCIRepositoryConfigCredentials(t *testing.T) {
	tgz := buildMatrixChartTGZ(t)
	listedHost := startOCIRegistry(t, "robot", "token", tgz)
	otherPath := &authRecorder{next: requireBasicAuth("robot", "token", buildOCIArtifact(t, "charts/"+matrixChart, matrixVersion, tgz))}
	otherServer := httptest.NewServer(otherPath)
	t.Cleanup(otherServer.Close)
	otherHost := strings.TrimPrefix(otherServer.URL, "http://")

	client, err := NewClient(
		WithRepositoryCredentials(
			RepositoryCredential{URL: "oci://" + listedHost + "/charts", Username: "robot", Password: "token"},
			RepositoryCredential{URL: "oci://" + otherHost + "/other", Username: "robot", Password: "token"},
		),
		// The credentials file has a wrong identity for the listed host. The entry must win.
		WithCredentialsFile(writeDockerConfig(t, listedHost)),
		WithPlainHTTP(true),
	)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	values, err := client.GetChartValues(context.Background(), "oci://"+listedHost+"/charts/"+matrixChart, "", matrixVersion)
	if err != nil || !strings.Contains(values, matrixMarker) {
		t.Fatalf("listed repository: values = %q, error = %v", values, err)
	}
	if _, err := client.ListChartVersions(context.Background(), "oci://"+otherHost+"/charts/"+matrixChart, ""); err == nil {
		t.Error("repository outside the entry path accepted a request without credentials")
	}
	if otherPath.sawAuth() {
		t.Error("repository outside the entry path received credentials")
	}
}

func TestOCITokenRealmOnAnotherHost(t *testing.T) {
	tgz := buildMatrixChartTGZ(t)
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "robot" || p != "token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"registry-token"}`))
	}))
	t.Cleanup(tokens.Close)
	artifact := buildOCIArtifact(t, "charts/"+matrixChart, matrixVersion, tgz)
	registryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer registry-token" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+tokens.URL+`/token",service="registry",scope="repository:charts/`+matrixChart+`:pull"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		artifact.ServeHTTP(w, r)
	}))
	t.Cleanup(registryServer.Close)
	host := strings.TrimPrefix(registryServer.URL, "http://")

	client, err := NewClient(WithRepositoryCredentials(RepositoryCredential{URL: "oci://" + host, Username: "robot", Password: "token"}), WithPlainHTTP(true))
	if err != nil {
		t.Fatal(err)
	}
	values, err := client.GetChartValues(context.Background(), "oci://"+host+"/charts/"+matrixChart, "", matrixVersion)
	if err != nil || !strings.Contains(values, matrixMarker) {
		t.Fatalf("values = %q, error = %v", values, err)
	}
}

// TestOCIRedirectDropsAuthorization guards the ORAS behavior that static OCI
// credentials rely on: Authorization is removed when a redirect leaves the origin.
func TestOCIRedirectDropsAuthorization(t *testing.T) {
	tgz := buildMatrixChartTGZ(t)
	artifact := buildOCIArtifact(t, "charts/"+matrixChart, matrixVersion, tgz)
	cdn := &authRecorder{next: artifact}
	cdnServer := httptest.NewServer(cdn)
	t.Cleanup(cdnServer.Close)
	// Same hostname, other port: Go copies Authorization to this redirect target.
	registryServer := httptest.NewServer(requireBasicAuth("robot", "token", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blobs/") {
			http.Redirect(w, r, cdnServer.URL+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		artifact.ServeHTTP(w, r)
	})))
	t.Cleanup(registryServer.Close)
	host := strings.TrimPrefix(registryServer.URL, "http://")

	client, err := NewClient(WithRepositoryCredentials(RepositoryCredential{URL: "oci://" + host, Username: "robot", Password: "token"}), WithPlainHTTP(true))
	if err != nil {
		t.Fatal(err)
	}
	values, err := client.GetChartValues(context.Background(), "oci://"+host+"/charts/"+matrixChart, "", matrixVersion)
	if err != nil || !strings.Contains(values, matrixMarker) {
		t.Fatalf("values = %q, error = %v", values, err)
	}
	if cdn.sawAuth() {
		t.Error("redirect target on another origin received Authorization")
	}
}
