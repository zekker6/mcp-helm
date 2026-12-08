package helm_client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"helm.sh/helm/v4/pkg/chart/loader"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"
	"helm.sh/helm/v4/pkg/repo/v1"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"

	"github.com/zekker6/mcp-helm/lib/helm_parser"
)

var tmpDir = "/tmp/helm_cache"

// DefaultRepoIndexMaxAge is how long a downloaded HTTP repository index is
// reused before it is downloaded again.
const DefaultRepoIndexMaxAge = 1 * time.Hour

// Bounds an entire repository operation, including retries and OCI blob reads.
const repositoryIOTimeout = 2 * time.Minute

type ClientOption func(*clientOptions)

type clientOptions struct {
	// OCI registry options
	credentialsFile string
	plainHTTP       bool

	// HTTP repository credentials, each bound to a repository URL
	credentialInputs      []RepositoryCredential
	repositoryCredentials []repositoryCredential

	// HTTP repository TLS options
	caFile                string
	insecureSkipTLSVerify bool

	// HTTP repository index cache
	repoIndexMaxAge  time.Duration
	indexMaxBytes    int64
	chartMaxBytes    int64
	ociMaxBytes      int64
	repoCacheBytes   int64
	repoCacheEntries int
}

// WithCredentialsFile sets the path to a Docker-style credentials file for OCI registries.
func WithCredentialsFile(path string) ClientOption {
	return func(o *clientOptions) {
		o.credentialsFile = path
	}
}

// WithPlainHTTP enables plain HTTP (no TLS) for OCI registry connections.
func WithPlainHTTP(enabled bool) ClientOption {
	return func(o *clientOptions) {
		o.plainHTTP = enabled
	}
}

// WithCAFile sets the CA certificate file for verifying HTTP repository server certificates.
func WithCAFile(caFile string) ClientOption {
	return func(o *clientOptions) {
		o.caFile = caFile
	}
}

// WithInsecureSkipTLSVerify disables TLS certificate verification for HTTP repositories.
func WithInsecureSkipTLSVerify(skip bool) ClientOption {
	return func(o *clientOptions) {
		o.insecureSkipTLSVerify = skip
	}
}

// WithRepoIndexMaxAge sets how long a downloaded HTTP repository index is reused
// before it is downloaded again. Zero downloads the index on every request.
func WithRepoIndexMaxAge(maxAge time.Duration) ClientOption {
	return func(o *clientOptions) {
		o.repoIndexMaxAge = maxAge
	}
}

type cachedRepo struct {
	repo    *repo.ChartRepository
	fetched time.Time
	used    time.Time
	size    int64
}

type HelmClient struct {
	settings *cli.EnvSettings

	options *clientOptions

	reposMu sync.Mutex
	repos   map[string]*cachedRepo
}

// NewClient creates a new HelmClient with optional configuration.
// It supports both HTTP Helm repositories and OCI registries. MCP_HELM_* resource
// limit environment variables are read once per client, before applying opts.
// Invalid resource limits return an error without contacting a repository.
//
// OCI registries use WithCredentialsFile, or Helm's default registry
// configuration, with a fallback to the Docker configuration. HTTP repositories
// use WithRepositoryCredentials.
func NewClient(opts ...ClientOption) (*HelmClient, error) {
	options := defaultClientOptions()
	if err := options.loadLimitEnv(detectCacheSizing); err != nil {
		return nil, fmt.Errorf("invalid Helm resource limits: %w", err)
	}
	for _, opt := range opts {
		opt(options)
	}
	if err := options.validateRepositoryCredentials(); err != nil {
		return nil, err
	}

	settings := cli.New()
	settings.RegistryConfig = path.Join(tmpDir, "helm-registry.conf")
	return &HelmClient{settings: settings, options: options}, nil
}

func (c *HelmClient) newRegistryClient(credsFile string, httpClient *http.Client, extra ...registry.ClientOption) (*registry.Client, error) {
	opts := []registry.ClientOption{
		registry.ClientOptEnableCache(true),
		registry.ClientOptHTTPClient(httpClient),
		registry.ClientOptCredentialsFile(credsFile),
	}
	if c.options.plainHTTP {
		opts = append(opts, registry.ClientOptPlainHTTP())
	}
	return registry.NewClient(append(opts, extra...)...)
}

// ociTags lists the tags of an OCI chart reference. Both callers wrap the same
// SDK call in the same span, so the span lives here rather than at either.
func (c *HelmClient) ociTags(ctx context.Context, repoURL, ref string) (tags []string, err error) {
	ctx, span := startClientSpan(ctx, spanOCITags, ociRefAttributes(repoURL, ref)...)
	defer func() { endSpan(ctx, span, err) }()
	ctx, cancel := context.WithTimeout(ctx, repositoryIOTimeout)
	defer cancel()

	client, closeIdle, err := c.newOperationRegistryClient(ctx, ref, nil)
	if err != nil {
		return nil, err
	}
	defer closeIdle()
	tags, err = client.Tags(ref)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return tags, err
}

// ociPull pulls a chart from an OCI registry.
func (c *HelmClient) ociPull(ctx context.Context, repoURL, ref string) (result *registry.PullResult, err error) {
	ctx, span := startClientSpan(ctx, spanOCIPull, ociRefAttributes(repoURL, ref)...)
	defer func() { endSpan(ctx, span, err) }()
	ctx, cancel := context.WithTimeout(ctx, repositoryIOTimeout)
	defer cancel()

	client, closeIdle, err := c.newOperationRegistryClient(ctx, ref, newByteBudget(c.options.ociMaxBytes))
	if err != nil {
		return nil, err
	}
	defer closeIdle()
	result, err = client.Pull(ref, registry.PullOptWithChart(true))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return result, err
}

// Each OCI operation needs its own transport because Helm creates background
// contexts internally. A shared transport cannot carry concurrent callers' deadlines.
func (c *HelmClient) newOperationRegistryClient(ctx context.Context, ref string, budget *byteBudget) (*registry.Client, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	credsFile := c.settings.RegistryConfig
	if c.options.credentialsFile != "" {
		credsFile = c.options.credentialsFile
	}
	httpClient, closeIdle := newRegistryHTTPClient(ctx, budget)
	authorizer := auth.Client{Client: httpClient, Cache: auth.NewCache()}
	authorizer.SetUserAgent("mcp-helm")
	if static := c.options.ociCredentialFor(ref); static != nil {
		// ORAS calls this with the registry host. It sends the credential to
		// that registry and to the token service the registry names.
		authorizer.Credential = func(_ context.Context, host string) (auth.Credential, error) {
			if ociHost(host) != static.origin.host {
				return auth.EmptyCredential, ctx.Err()
			}
			return auth.Credential{Username: static.username, Password: static.password}, ctx.Err()
		}
	} else {
		// Match Helm's credentials-file and Docker fallback while using the
		// operation context for native credential helpers.
		storeOptions := credentials.StoreOptions{AllowPlaintextPut: true, DetectDefaultNativeStore: true}
		fileStore, err := credentials.NewStore(credsFile, storeOptions)
		if err != nil {
			closeIdle()
			return nil, nil, err
		}
		var store credentials.Store = fileStore
		if docker, err := credentials.NewStoreFromDocker(storeOptions); err == nil {
			store = credentials.NewStoreWithFallbacks(store, docker)
		}
		credential := credentials.Credential(store)
		authorizer.Credential = func(_ context.Context, host string) (auth.Credential, error) {
			return credential(ctx, host)
		}
	}
	client, err := c.newRegistryClient(credsFile, httpClient, registry.ClientOptAuthorizer(authorizer))
	if err != nil {
		closeIdle()
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		closeIdle()
		return nil, nil, err
	}
	return client, closeIdle, nil
}

// ociRegistryHost extracts the registry host from an OCI URL,
// e.g. "oci://registry.example.com/org/chart" -> "registry.example.com".
func ociRegistryHost(repoURL string) string {
	ref := strings.TrimPrefix(repoURL, "oci://")
	if i := strings.IndexByte(ref, '/'); i != -1 {
		ref = ref[:i]
	}
	return ref
}

func IsOCI(url string) bool {
	return registry.IsOCI(url)
}

func parseOCIReference(repoURL, chartName, version string) string {
	ref := strings.TrimPrefix(repoURL, "oci://")

	// Remove any existing tag from ref for comparison
	refWithoutTag := ref
	if idx := strings.Index(ref, ":"); idx != -1 {
		refWithoutTag = ref[:idx]
	}

	// If chartName is provided, only append if not already at the end of the URL
	if chartName != "" {
		refWithoutTag = strings.TrimSuffix(refWithoutTag, "/")
		// Check if the URL already ends with the chart name
		if !strings.HasSuffix(refWithoutTag, "/"+chartName) && refWithoutTag != chartName {
			ref = refWithoutTag + "/" + chartName
		} else {
			ref = refWithoutTag
		}
	}

	// Append version/tag if provided
	if version != "" {
		ref = ref + ":" + version
	}

	return ref
}

func ExtractChartNameFromOCI(repoURL string) string {
	ref := strings.TrimPrefix(repoURL, "oci://")
	parts := strings.Split(ref, "/")
	if len(parts) > 0 {
		// The last part is the chart name (may include :tag)
		chartName := parts[len(parts)-1]
		// Remove any tag suffix
		if idx := strings.Index(chartName, ":"); idx != -1 {
			chartName = chartName[:idx]
		}
		return chartName
	}
	return ""
}

func (c *HelmClient) getRepo(ctx context.Context, name, url string) (chartRepo *repo.ChartRepository, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, repositoryIOTimeout)
	defer cancel()
	c.reposMu.Lock()
	defer c.reposMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if c.repos == nil {
		c.repos = make(map[string]*cachedRepo)
	}

	// An expired entry is replaced with a new ChartRepository rather than
	// updated in place, so callers still reading the previous IndexFile keep a
	// consistent snapshot.
	if v, exists := c.repos[name]; exists && c.options != nil && time.Since(v.fetched) < c.options.repoIndexMaxAge {
		v.used = time.Now()
		return v.repo, nil
	}

	// Opened after the cache check: a served-from-cache repository does no
	// index fetch, and a span for it would report the fetch as free.
	_, span := startClientSpan(ctx, spanRepoIndex, repositoryAttributes(url)...)
	defer func() { endSpan(ctx, span, err) }()

	entry := &repo.Entry{
		Name: "index",
		URL:  url,
	}

	limits := c.options
	if limits == nil {
		limits = defaultClientOptions()
	}
	providers := getter.Providers{{Schemes: []string{"http", "https"}, New: func(_ ...getter.Option) (getter.Getter, error) {
		return c.newHTTPGetter(ctx, url, limits.indexMaxBytes)
	}}}
	chartRepo, err = repo.NewChartRepository(entry, providers)
	if err != nil {
		return nil, fmt.Errorf("failed to create chart repository: %v", err)
	}

	cacheDir, err := os.MkdirTemp("", "helm-index-")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary index directory: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(cacheDir); cleanupErr != nil {
			chartRepo = nil
			err = errors.Join(err, fmt.Errorf("failed to remove temporary index directory: %w", cleanupErr))
		}
	}()
	chartRepo.CachePath = cacheDir
	indexFileLocation, err := chartRepo.DownloadIndexFile()
	if err != nil {
		return nil, fmt.Errorf("failed to download repository index: %w", err)
	}

	file, err := repo.LoadIndexFile(indexFileLocation)
	if err != nil {
		return nil, fmt.Errorf("failed to load index file: %v", err)
	}
	chartRepo.IndexFile = file
	chartRepo.IndexFile.SortEntries()

	info, err := os.Stat(indexFileLocation)
	if err != nil {
		return nil, fmt.Errorf("failed to stat index file: %w", err)
	}
	// Snapshots only serve index lookups; the downloader would retain this request's context.
	chartRepo.Client = nil
	c.cacheRepo(name, chartRepo, info.Size(), limits)
	return chartRepo, nil
}

func (c *HelmClient) ListCharts(ctx context.Context, repoURL string) (names []string, err error) {
	ctx, op := startOperation(ctx, operationListCharts, repoURL)
	defer func() { op.end(ctx, err) }()

	if IsOCI(repoURL) {
		// For OCI, each repository contains a single chart
		// Return the chart name extracted from the URL
		chartName := ExtractChartNameFromOCI(repoURL)
		if chartName == "" {
			return nil, fmt.Errorf("invalid OCI reference: cannot extract chart name from %s", repoURL)
		}

		op.setAttributes(attribute.Int(attrHelmChartCount, 1))

		return []string{chartName}, nil
	}

	helmRepo, err := c.getRepo(ctx, repoURL, repoURL)
	if err != nil {
		return nil, fmt.Errorf("failed to add repository: %w", err)
	}

	charts := make(map[string]bool)
	for _, entry := range helmRepo.IndexFile.Entries {
		for _, version := range entry {
			if !charts[version.Name] {
				charts[version.Name] = true
				break
			}
		}
	}

	chartsList := make([]string, 0, len(charts))
	for chart := range charts {
		chartsList = append(chartsList, chart)
	}
	sort.Strings(chartsList)

	op.setAttributes(attribute.Int(attrHelmChartCount, len(chartsList)))

	return chartsList, nil
}

func (c *HelmClient) ListChartVersions(ctx context.Context, repoURL string, chart string) (versions []string, err error) {
	ctx, op := startOperation(ctx, operationListChartVersions, repoURL,
		attribute.String(attrHelmChartName, chart))
	defer func() { op.end(ctx, err) }()

	if IsOCI(repoURL) {
		ref := parseOCIReference(repoURL, chart, "")
		tags, err := c.ociTags(ctx, repoURL, ref)
		if err != nil {
			return nil, fmt.Errorf("failed to list tags for OCI chart %s: %w", ref, err)
		}

		op.setAttributes(attribute.Int(attrHelmVersionCount, len(tags)))

		// Tags are already sorted in descending semver order by Helm's registry package
		return tags, nil
	}

	helmRepo, err := c.getRepo(ctx, repoURL, repoURL)
	if err != nil {
		return nil, fmt.Errorf("failed to add repository: %w", err)
	}

	versions = make([]string, 0)
	for k, v := range helmRepo.IndexFile.Entries {
		if k != chart {
			continue
		}

		for _, ver := range v {
			versions = append(versions, ver.Version)
		}
	}
	// Do not sort version as those were sorted in original index file

	op.setAttributes(attribute.Int(attrHelmVersionCount, len(versions)))

	return versions, nil
}

func (c *HelmClient) GetChartValues(ctx context.Context, repoURL, chartName, version string) (values string, err error) {
	ctx, op := startOperation(ctx, operationGetChartValues, repoURL,
		attribute.String(attrHelmChartName, chartName),
		attribute.String(attrHelmChartVersion, version))
	defer func() { op.end(ctx, err) }()

	loadedChart, err := c.loadChart(ctx, repoURL, chartName, version)
	if err != nil {
		return "", fmt.Errorf("failed to load chart %s version %s: %w", chartName, version, err)
	}

	var rawContent []byte
	for _, file := range loadedChart.Raw {
		if file.Name != "values.yaml" {
			continue
		}
		rawContent = file.Data
		break
	}

	return string(rawContent), nil
}

func (c *HelmClient) GetChartContents(ctx context.Context, repoURL, chartName, version string, recursive bool, paths []string) (contents string, err error) {
	ctx, op := startOperation(ctx, operationGetChartContents, repoURL,
		attribute.String(attrHelmChartName, chartName),
		attribute.String(attrHelmChartVersion, version),
		attribute.Bool(attrHelmRecursive, recursive))
	defer func() { op.end(ctx, err) }()

	loadedChart, err := c.loadChart(ctx, repoURL, chartName, version)
	if err != nil {
		return "", fmt.Errorf("failed to load chart %s version %s: %w", chartName, version, err)
	}

	if loadedChart == nil {
		return "", fmt.Errorf("chart %s version %s not found", chartName, version)
	}

	_, parseSpan := startInternalSpan(ctx, spanParseContents, attribute.Bool(attrHelmRecursive, recursive))
	contents, err = helm_parser.GetChartContents(loadedChart, recursive, paths)
	endSpan(ctx, parseSpan, err)
	if err != nil {
		return "", fmt.Errorf("failed to get chart contents for %s version %s: %v", chartName, version, err)
	}
	return contents, nil
}

// loadChart fetches a chart through whichever of the two loaders the repository
// URL selects. Its span exists to record that branch as helm.repository.type.
func (c *HelmClient) loadChart(ctx context.Context, repoURL string, chartName string, version string) (chart *chartv2.Chart, err error) {
	repoType := repositoryType(repoURL)

	ctx, span := startInternalSpan(ctx, spanLoadChart,
		attribute.String(attrHelmRepositoryType, repoType),
		attribute.String(attrHelmChartName, chartName),
		attribute.String(attrHelmChartVersion, version))
	defer func() { endSpan(ctx, span, err) }()

	if repoType == repositoryTypeOCI {
		return c.loadChartFromOCI(ctx, repoURL, chartName, version)
	}

	return c.loadChartFromHTTP(ctx, repoURL, chartName, version)
}

func (c *HelmClient) loadChartFromOCI(ctx context.Context, repoURL, chartName, version string) (*chartv2.Chart, error) {
	ref := parseOCIReference(repoURL, chartName, version)

	result, err := c.ociPull(ctx, repoURL, ref)
	if err != nil {
		return nil, fmt.Errorf("failed to pull OCI chart %s: %w", ref, err)
	}

	if result.Chart == nil || len(result.Chart.Data) == 0 {
		return nil, fmt.Errorf("no chart data returned for OCI chart %s", ref)
	}

	loadedChart, err := loader.LoadArchive(bytes.NewReader(result.Chart.Data))
	if err != nil {
		return nil, fmt.Errorf("failed to load OCI chart archive %s: %v", ref, err)
	}

	v2Chart, ok := loadedChart.(*chartv2.Chart)
	if !ok {
		return nil, fmt.Errorf("charts V3 format is not supported for OCI chart %s", ref)
	}

	return v2Chart, nil
}

func (c *HelmClient) loadChartFromHTTP(ctx context.Context, repoURL, chartName, version string) (*chartv2.Chart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, repositoryIOTimeout)
	defer cancel()
	// TODO: implement caching for values file
	helmRepo, err := c.getRepo(ctx, repoURL, repoURL)
	if err != nil {
		return nil, fmt.Errorf("failed to get repository: %w", err)
	}

	var cv *repo.ChartVersion
	for k, v := range helmRepo.IndexFile.Entries {
		if k != chartName {
			continue
		}
		for _, ver := range v {
			if ver.Version != version {
				continue
			}
			cv = ver
			break
		}
		if cv != nil {
			break
		}
	}
	if cv == nil {
		return nil, fmt.Errorf("failed to find chart %s version %s", chartName, version)
	}

	if len(cv.URLs) == 0 {
		return nil, fmt.Errorf("no download URLs found for chart %s version %s", chartName, version)
	}

	chartURL := cv.URLs[0]
	if !strings.HasPrefix(chartURL, "http://") && !strings.HasPrefix(chartURL, "https://") {
		repoBaseURL := strings.TrimSuffix(helmRepo.Config.URL, "/")
		chartURL = fmt.Sprintf("%s/%s", repoBaseURL, strings.TrimPrefix(chartURL, "/"))
	}

	limits := c.options
	if limits == nil {
		limits = defaultClientOptions()
	}
	g, err := c.newHTTPGetter(ctx, helmRepo.Config.URL, limits.chartMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to create chart downloader: %w", err)
	}
	_, downloadSpan := startClientSpan(ctx, spanChartDownload, chartDownloadAttributes(chartURL)...)
	archive, err := g.Get(chartURL)
	endSpan(ctx, downloadSpan, err)
	if err != nil {
		return nil, fmt.Errorf("failed to download chart %s version %s from %s: %w", chartName, version, chartURL, err)
	}

	loadedChart, err := loader.LoadArchive(archive)
	if err != nil {
		return nil, fmt.Errorf("failed to load chart archive: %w", err)
	}

	v2Chart, ok := loadedChart.(*chartv2.Chart)
	if !ok {
		return nil, fmt.Errorf("charts V3 format is not supported")
	}

	return v2Chart, nil
}

func (c *HelmClient) GetChartLatestVersion(ctx context.Context, repoURL, chartName string) (latestVersion string, err error) {
	ctx, op := startOperation(ctx, operationGetLatestVersion, repoURL,
		attribute.String(attrHelmChartName, chartName))
	defer func() { op.end(ctx, err) }()

	if IsOCI(repoURL) {
		ref := parseOCIReference(repoURL, chartName, "")
		tags, err := c.ociTags(ctx, repoURL, ref)
		if err != nil {
			return "", fmt.Errorf("failed to list tags for OCI chart %s: %w", ref, err)
		}
		if len(tags) == 0 {
			return "", fmt.Errorf("no versions found for OCI chart %s", ref)
		}
		// An empty constraint skips prereleases, same as helm without --devel.
		tag, err := registry.GetTagMatchingVersionOrConstraint(tags, "")
		if err != nil {
			return "", fmt.Errorf("no stable version found for OCI chart %s: %v", ref, err)
		}

		op.setAttributes(attribute.String(attrHelmChartVersion, tag))

		return tag, nil
	}

	helmRepo, err := c.getRepo(ctx, repoURL, repoURL)
	if err != nil {
		return "", fmt.Errorf("failed to get repository: %w", err)
	}

	// An empty version skips prereleases, same as helm without --devel.
	latest, err := helmRepo.IndexFile.Get(chartName, "")
	if err != nil {
		return "", fmt.Errorf("failed to find latest stable version of chart %s in repository %s: %v", chartName, repoURL, err)
	}

	op.setAttributes(attribute.String(attrHelmChartVersion, latest.Version))

	return latest.Version, nil
}

func (c *HelmClient) GetChartLatestValues(ctx context.Context, repoURL, chartName string) (values string, err error) {
	ctx, op := startOperation(ctx, operationGetLatestValues, repoURL,
		attribute.String(attrHelmChartName, chartName))
	defer func() { op.end(ctx, err) }()

	v, err := c.GetChartLatestVersion(ctx, repoURL, chartName)
	if err != nil {
		return "", fmt.Errorf("failed to get chart %s version %s: %w", chartName, v, err)
	}

	op.setAttributes(attribute.String(attrHelmChartVersion, v))

	return c.GetChartValues(ctx, repoURL, chartName, v)
}

func (c *HelmClient) GetChartDependencies(ctx context.Context, repoURL, chartName, version string) (deps []string, err error) {
	ctx, op := startOperation(ctx, operationGetChartDependencies, repoURL,
		attribute.String(attrHelmChartName, chartName),
		attribute.String(attrHelmChartVersion, version))
	defer func() { op.end(ctx, err) }()

	loadedChart, err := c.loadChart(ctx, repoURL, chartName, version)
	if err != nil {
		return nil, fmt.Errorf("failed to load chart %s version %s: %w", chartName, version, err)
	}

	if loadedChart == nil {
		return nil, fmt.Errorf("chart %s version %s not found", chartName, version)
	}

	deps, err = helm_parser.GetChartDependencies(loadedChart)
	if err != nil {
		return nil, fmt.Errorf("failed to get dependencies for chart %s version %s: %v", chartName, version, err)
	}

	op.setAttributes(attribute.Int(attrHelmDependencyCount, len(deps)))

	return deps, nil
}

func (c *HelmClient) GetChartImages(ctx context.Context, repoURL, chartName, version string, customValues map[string]any, recursive bool) (images []helm_parser.ImageReference, err error) {
	ctx, op := startOperation(ctx, operationGetChartImages, repoURL,
		attribute.String(attrHelmChartName, chartName),
		attribute.String(attrHelmChartVersion, version),
		attribute.Bool(attrHelmRecursive, recursive))
	defer func() { op.end(ctx, err) }()

	loadedChart, err := c.loadChart(ctx, repoURL, chartName, version)
	if err != nil {
		return nil, fmt.Errorf("failed to load chart %s version %s: %w", chartName, version, err)
	}

	if loadedChart == nil {
		return nil, fmt.Errorf("chart %s version %s not found", chartName, version)
	}

	parseCtx, parseSpan := startInternalSpan(ctx, spanParseImages, attribute.Bool(attrHelmRecursive, recursive))
	images, err = helm_parser.GetChartImages(parseCtx, loadedChart, customValues, recursive)
	endSpan(ctx, parseSpan, err)
	if err != nil {
		return nil, fmt.Errorf("failed to extract images from chart %s version %s: %v", chartName, version, err)
	}

	op.setAttributes(attribute.Int(attrHelmImageCount, len(images)))

	return images, nil
}
