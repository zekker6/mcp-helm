package helm_client

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"helm.sh/helm/v4/pkg/repo/v1"
	orasregistry "oras.land/oras-go/v2/registry"
)

// RepositoryCredential binds Basic Auth and an mTLS client certificate to one
// HTTP(S) repository URL, or Basic Auth to one oci:// registry path.
type RepositoryCredential struct {
	URL      string
	Username string
	Password string
	CertFile string
	KeyFile  string
}

// WithRepositoryCredentials sets credentials for HTTP(S) repositories and OCI
// registries. A requested repository uses the entry with the same scheme and host
// and the longest matching path prefix. HTTP(S) credentials go only to that
// entry's scheme, host and port. OCI credentials go to the entry's registry and to
// the token service that registry names. Repositories without a matching entry
// receive no credentials from these entries. A matching OCI entry takes
// precedence over WithCredentialsFile.
func WithRepositoryCredentials(creds ...RepositoryCredential) ClientOption {
	return func(o *clientOptions) {
		o.credentialInputs = append(o.credentialInputs, creds...)
	}
}

// LoadRepositoryConfig reads repository credentials from a Helm repositories.yaml
// file. It skips entries without credentials. It rejects settings that this
// client does not apply per repository or that forward credentials to other origins.
// It replaces ${NAME} in url, username, password, certFile and keyFile with the
// value of the environment variable NAME, and returns an error if NAME is not set.
func LoadRepositoryConfig(path string) ([]RepositoryCredential, error) {
	file, err := repo.LoadFile(path)
	if err != nil {
		return nil, err
	}
	var creds []RepositoryCredential
	for i, e := range file.Repositories {
		if e == nil {
			continue
		}
		switch {
		case e.PassCredentialsAll:
			return nil, fmt.Errorf("repository %d (%q): pass_credentials_all is not supported", i+1, e.Name)
		case e.CAFile != "":
			return nil, fmt.Errorf("repository %d (%q): caFile is not supported; configure the CA for all repositories", i+1, e.Name)
		case e.InsecureSkipTLSVerify:
			return nil, fmt.Errorf("repository %d (%q): insecure_skip_tls_verify is not supported; configure it for all repositories", i+1, e.Name)
		}
		if e.Username == "" && e.Password == "" && e.CertFile == "" && e.KeyFile == "" {
			continue
		}
		for _, field := range []*string{&e.URL, &e.Username, &e.Password, &e.CertFile, &e.KeyFile} {
			if *field, err = expandEnv(*field); err != nil {
				return nil, fmt.Errorf("repository %d (%q): %w", i+1, e.Name, err)
			}
		}
		creds = append(creds, RepositoryCredential{
			URL: e.URL, Username: e.Username, Password: e.Password, CertFile: e.CertFile, KeyFile: e.KeyFile,
		})
	}
	return creds, nil
}

var envReference = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${NAME} references once, after YAML parsing, so a value
// cannot add YAML structure or other references. Other "$" text stays as written
// because passwords that Helm writes can contain "$".
func expandEnv(s string) (string, error) {
	var missing string
	expanded := envReference.ReplaceAllStringFunc(s, func(ref string) string {
		name := ref[2 : len(ref)-1]
		value, ok := os.LookupEnv(name)
		if !ok && missing == "" {
			missing = name
		}
		return value
	})
	if missing != "" {
		return "", fmt.Errorf("environment variable %s is not set", missing)
	}
	return expanded, nil
}

type credentialOrigin struct {
	scheme string
	host   string
}

func originOf(u *url.URL) credentialOrigin {
	if u.Scheme == "oci" {
		return credentialOrigin{"oci", ociHost(u.Host)}
	}
	return credentialOrigin{u.Scheme, strings.ToLower(u.Host)}
}

// ociHost maps Docker Hub aliases to the host ORAS contacts.
func ociHost(host string) string {
	return orasregistry.Reference{Registry: strings.ToLower(host)}.Host()
}

type repositoryCredential struct {
	origin   credentialOrigin
	path     string
	username string
	password string
	certFile string
	keyFile  string
}

// matchPath returns the escaped path without a trailing slash. A server can
// resolve dot segments to a path outside the matched prefix, so they never match.
func matchPath(u *url.URL) (string, bool) {
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return "", false
		}
	}
	return strings.TrimRight(u.EscapedPath(), "/"), true
}

func parseRepositoryCredential(in RepositoryCredential) (repositoryCredential, error) {
	u, err := url.Parse(in.URL)
	// Errors do not quote the URL because it can contain user information.
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "oci") || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(u.Host, "*%") || strings.HasSuffix(u.Host, ":") || u.ForceQuery || u.RawQuery != "" ||
		strings.Contains(in.URL, "#") {
		return repositoryCredential{}, errors.New("URL must be an http, https or oci repository URL without user information, query or fragment")
	}
	path, ok := matchPath(u)
	if !ok {
		return repositoryCredential{}, errors.New("URL path must not contain dot segments")
	}
	switch {
	case (in.Username == "") != (in.Password == ""):
		return repositoryCredential{}, errors.New("username and password must be set together")
	case (in.CertFile == "") != (in.KeyFile == ""):
		return repositoryCredential{}, errors.New("client certificate and key files must be set together")
	case in.Username == "" && in.CertFile == "":
		return repositoryCredential{}, errors.New("entry has no credentials")
	case in.CertFile != "" && u.Scheme == "oci":
		return repositoryCredential{}, errors.New("client certificates are not supported for OCI registries")
	case in.CertFile != "" && u.Scheme != "https":
		return repositoryCredential{}, errors.New("a client certificate requires an https URL")
	}
	return repositoryCredential{
		origin: originOf(u), path: path,
		username: in.Username, password: in.Password, certFile: in.CertFile, keyFile: in.KeyFile,
	}, nil
}

func (o *clientOptions) validateRepositoryCredentials() error {
	o.repositoryCredentials = make([]repositoryCredential, 0, len(o.credentialInputs))
	for i, in := range o.credentialInputs {
		cred, err := parseRepositoryCredential(in)
		if err != nil {
			return fmt.Errorf("repository credential %d: %w", i+1, err)
		}
		for j, other := range o.repositoryCredentials {
			if other.origin == cred.origin && other.path == cred.path {
				return fmt.Errorf("repository credential %d duplicates the URL of entry %d", i+1, j+1)
			}
		}
		o.repositoryCredentials = append(o.repositoryCredentials, cred)
	}
	return nil
}

// repositoryCredentialFor returns the entry with the longest path prefix that
// matches repoURL on a path segment boundary, or nil.
func (o *clientOptions) repositoryCredentialFor(repoURL *url.URL) *repositoryCredential {
	path, ok := matchPath(repoURL)
	if !ok {
		return nil
	}
	return o.matchCredential(originOf(repoURL), path)
}

// ociCredentialFor returns the entry for an OCI reference such as
// "registry.example.com/org/chart:1.0.0", or nil.
func (o *clientOptions) ociCredentialFor(reference string) *repositoryCredential {
	ref, err := orasregistry.ParseReference(reference)
	if err != nil {
		return nil
	}
	return o.matchCredential(credentialOrigin{"oci", ociHost(ref.Registry)}, "/"+ref.Repository)
}

func (o *clientOptions) matchCredential(origin credentialOrigin, path string) *repositoryCredential {
	var best *repositoryCredential
	for i := range o.repositoryCredentials {
		cred := &o.repositoryCredentials[i]
		if cred.origin == origin && (path == cred.path || strings.HasPrefix(path, cred.path+"/")) &&
			(best == nil || len(cred.path) > len(best.path)) {
			best = cred
		}
	}
	return best
}
