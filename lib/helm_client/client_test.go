package helm_client

import (
	"context"
	"strings"
	"testing"
	"time"

	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/repo/v1"
)

const (
	testRepoURL   = "https://zekker6.github.io/helm-charts"
	testChartName = "readeck"

	testOCIRepoURL   = "oci://ghcr.io/victoriametrics/helm-charts/victoria-logs-single"
	testOCIChartName = "" // Chart name is in the URL
)

func newTestClient(t *testing.T) *HelmClient {
	t.Helper()
	client, err := NewClient()
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	return client
}

func TestNewClient(t *testing.T) {
	client, err := NewClient()
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if client == nil {
		t.Fatal("NewClient() returned nil")
	} else if client.settings == nil {
		t.Fatal("client.settings is nil")
	}
}

func TestListCharts(t *testing.T) {
	client := newTestClient(t)
	charts, err := client.ListCharts(context.Background(), testRepoURL)
	if err != nil {
		t.Fatalf("ListCharts() error = %v", err)
	}
	if len(charts) == 0 {
		t.Fatal("ListCharts() returned empty list")
	}

	// Check if readeck chart is in the list
	found := false
	for _, chart := range charts {
		if chart == testChartName {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ListCharts() did not return the expected chart %s", testChartName)
	}
}

func TestListChartVersions(t *testing.T) {
	client := newTestClient(t)
	versions, err := client.ListChartVersions(context.Background(), testRepoURL, testChartName)
	if err != nil {
		t.Fatalf("ListChartVersions() error = %v", err)
	}
	if len(versions) == 0 {
		t.Fatal("ListChartVersions() returned empty list")
	}
}

func TestGetChartLatestVersion(t *testing.T) {
	client := newTestClient(t)
	version, err := client.GetChartLatestVersion(context.Background(), testRepoURL, testChartName)
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}
	if version == "" {
		t.Fatal("GetChartLatestVersion() returned empty version")
	}
}

func TestGetChartLatestVersionSkipsPrereleases(t *testing.T) {
	const repoURL = "https://charts.example.com"
	idx := &repo.IndexFile{Entries: map[string]repo.ChartVersions{
		"app": {
			{Metadata: &chartv2.Metadata{Name: "app", Version: "1.9.0"}},
			{Metadata: &chartv2.Metadata{Name: "app", Version: "2.0.0-rc.1"}},
		},
	}}
	idx.SortEntries()
	client := &HelmClient{
		options: &clientOptions{repoIndexMaxAge: time.Hour},
		repos:   map[string]*cachedRepo{repoURL: {repo: &repo.ChartRepository{IndexFile: idx}, fetched: time.Now()}},
	}

	version, err := client.GetChartLatestVersion(context.Background(), repoURL, "app")
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}
	if version != "1.9.0" {
		t.Fatalf("GetChartLatestVersion() = %q, want %q", version, "1.9.0")
	}
}

func TestGetChartValues(t *testing.T) {
	client := newTestClient(t)

	// Get the latest version first
	version, err := client.GetChartLatestVersion(context.Background(), testRepoURL, testChartName)
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}

	values, err := client.GetChartValues(context.Background(), testRepoURL, testChartName, version)
	if err != nil {
		t.Fatalf("GetChartValues() error = %v", err)
	}
	if values == "" {
		t.Fatal("GetChartValues() returned empty values")
	}

	// Check if the values contain some YAML structure (any key-value pair)
	if !strings.Contains(values, ":") {
		t.Fatal("GetChartValues() did not return expected YAML structure")
	}
}

func TestGetChartLatestValues(t *testing.T) {
	client := newTestClient(t)
	values, err := client.GetChartLatestValues(context.Background(), testRepoURL, testChartName)
	if err != nil {
		t.Fatalf("GetChartLatestValues() error = %v", err)
	}
	if values == "" {
		t.Fatal("GetChartLatestValues() returned empty values")
	}
}

func TestGetChartContents(t *testing.T) {
	client := newTestClient(t)

	// Get the latest version first
	version, err := client.GetChartLatestVersion(context.Background(), testRepoURL, testChartName)
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}

	// Test without recursion
	contents, err := client.GetChartContents(context.Background(), testRepoURL, testChartName, version, false, nil)
	if err != nil {
		t.Fatalf("GetChartContents(recursive=false) error = %v", err)
	}
	if contents == "" {
		t.Fatal("GetChartContents(recursive=false) returned empty contents")
	}

	// Test with recursion
	contentsRecursive, err := client.GetChartContents(context.Background(), testRepoURL, testChartName, version, true, nil)
	if err != nil {
		t.Fatalf("GetChartContents(recursive=true) error = %v", err)
	}
	if contentsRecursive == "" {
		t.Fatal("GetChartContents(recursive=true) returned empty contents")
	}

	// Recursive contents should be longer or equal to non-recursive contents
	if len(contentsRecursive) < len(contents) {
		t.Fatal("Recursive contents should be longer or equal to non-recursive contents")
	}
}

func TestGetChartDependencies(t *testing.T) {
	client := newTestClient(t)

	// Get the latest version first
	version, err := client.GetChartLatestVersion(context.Background(), testRepoURL, testChartName)
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}

	deps, err := client.GetChartDependencies(context.Background(), testRepoURL, testChartName, version)
	if err != nil {
		t.Fatalf("GetChartDependencies() error = %v", err)
	}

	// Note: The test chart may or may not have dependencies, so we don't assert on the length
	// Just ensure the function runs without error and returns a valid slice
	if deps == nil {
		t.Fatal("GetChartDependencies() returned nil slice")
	}
}

func TestGetChartImages(t *testing.T) {
	client := newTestClient(t)

	// Get the latest version first
	version, err := client.GetChartLatestVersion(context.Background(), testRepoURL, testChartName)
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}

	images, err := client.GetChartImages(context.Background(), testRepoURL, testChartName, version, nil, false)
	if err != nil {
		t.Fatalf("GetChartImages() error = %v", err)
	}

	// The chart should have at least one image
	if len(images) == 0 {
		t.Fatal("GetChartImages() returned no images")
	}

	// Check that images have required fields
	for _, img := range images {
		if img.FullImage == "" {
			t.Error("Image has empty FullImage")
		}
		if img.Source == "" {
			t.Error("Image has empty Source")
		}
	}

	t.Logf("Found %d images:", len(images))
	for _, img := range images {
		t.Logf("  - %s (from %s)", img.FullImage, img.Source)
	}
}

func TestIsOCI(t *testing.T) {
	tests := []struct {
		url      string
		expected bool
	}{
		{"oci://ghcr.io/org/charts/mychart", true},
		{"oci://docker.io/library/mysql", true},
		{"oci://registry.example.com/helm/app:1.0.0", true},
		{"https://charts.example.com", false},
		{"http://localhost:8080", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			if got := IsOCI(tt.url); got != tt.expected {
				t.Errorf("IsOCI(%q) = %v, want %v", tt.url, got, tt.expected)
			}
		})
	}
}

func TestParseOCIReference(t *testing.T) {
	tests := []struct {
		repoURL   string
		chartName string
		version   string
		expected  string
	}{
		{"oci://ghcr.io/org/charts", "mychart", "1.0.0", "ghcr.io/org/charts/mychart:1.0.0"},
		{"oci://ghcr.io/org/charts/mychart", "", "1.0.0", "ghcr.io/org/charts/mychart:1.0.0"},
		{"oci://ghcr.io/org/charts/mychart", "", "", "ghcr.io/org/charts/mychart"},
		{"oci://docker.io/library/mysql", "", "8.0", "docker.io/library/mysql:8.0"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			if got := parseOCIReference(tt.repoURL, tt.chartName, tt.version); got != tt.expected {
				t.Errorf("parseOCIReference(%q, %q, %q) = %v, want %v", tt.repoURL, tt.chartName, tt.version, got, tt.expected)
			}
		})
	}
}

func TestExtractChartNameFromOCI(t *testing.T) {
	tests := []struct {
		url      string
		expected string
	}{
		{"oci://ghcr.io/org/charts/mychart", "mychart"},
		{"oci://ghcr.io/org/charts/mychart:1.0.0", "mychart"},
		{"oci://docker.io/library/mysql", "mysql"},
		{"oci://registry.example.com/app", "app"},
	}

	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			if got := ExtractChartNameFromOCI(tt.url); got != tt.expected {
				t.Errorf("ExtractChartNameFromOCI(%q) = %v, want %v", tt.url, got, tt.expected)
			}
		})
	}
}

func TestListChartsOCI(t *testing.T) {
	client := newTestClient(t)
	charts, err := client.ListCharts(context.Background(), testOCIRepoURL)
	if err != nil {
		t.Fatalf("ListCharts() error = %v", err)
	}
	if len(charts) == 0 {
		t.Fatal("ListCharts() returned empty list for OCI")
	}

	// For OCI, should return the chart name from the URL
	if charts[0] != "victoria-logs-single" {
		t.Errorf("ListCharts() = %v, expected [victoria-logs-single]", charts)
	}
}

func TestListChartVersionsOCI(t *testing.T) {
	client := newTestClient(t)
	versions, err := client.ListChartVersions(context.Background(), testOCIRepoURL, testOCIChartName)
	if err != nil {
		t.Fatalf("ListChartVersions() error = %v", err)
	}
	if len(versions) == 0 {
		t.Fatal("ListChartVersions() returned empty list for OCI")
	}
	t.Logf("Found %d versions for OCI chart", len(versions))
}

func TestGetChartLatestVersionOCI(t *testing.T) {
	client := newTestClient(t)
	version, err := client.GetChartLatestVersion(context.Background(), testOCIRepoURL, testOCIChartName)
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}
	if version == "" {
		t.Fatal("GetChartLatestVersion() returned empty version for OCI")
	}
	t.Logf("Latest OCI chart version: %s", version)
}

func TestGetChartValuesOCI(t *testing.T) {
	client := newTestClient(t)

	version, err := client.GetChartLatestVersion(context.Background(), testOCIRepoURL, testOCIChartName)
	if err != nil {
		t.Fatalf("GetChartLatestVersion() error = %v", err)
	}

	values, err := client.GetChartValues(context.Background(), testOCIRepoURL, testOCIChartName, version)
	if err != nil {
		t.Fatalf("GetChartValues() error = %v", err)
	}
	if values == "" {
		t.Fatal("GetChartValues() returned empty values for OCI")
	}

	if !strings.Contains(values, ":") {
		t.Fatal("GetChartValues() did not return expected YAML structure for OCI")
	}
}

func TestClientOptions(t *testing.T) {
	client, err := NewClient(
		WithPlainHTTP(true),
		WithRepositoryCredentials(RepositoryCredential{URL: "https://charts.example.com", Username: "user", Password: "pass"}),
	)
	if err != nil {
		t.Fatalf("NewClient() with options error = %v", err)
	}
	if client == nil {
		t.Fatal("NewClient() with options returned nil")
	} else if !client.options.plainHTTP || len(client.options.repositoryCredentials) != 1 {
		t.Fatal("NewClient() did not apply the options")
	}
}
