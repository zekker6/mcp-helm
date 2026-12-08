package helm_client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHTTPDownloadCustomTLS(t *testing.T) {
	archive := testChartArchive(t)
	mirror := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) != 0 {
			http.Error(w, "unexpected client certificate", http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/index.yaml" {
			_, _ = w.Write(createTestIndex(""))
			return
		}
		_, _ = w.Write(archive)
	}))
	mirror.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert}
	mirror.StartTLS()
	defer mirror.Close()

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "client certificate missing", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/index.yaml" {
			_, _ = w.Write(createTestIndex(""))
			return
		}
		switch r.URL.Path {
		case "/mirror/index.yaml":
			_, _ = w.Write(createTestIndex(""))
		case "/mirror/charts/test-chart-1.0.0.tgz":
			http.Redirect(w, r, mirror.URL+"/chart.tgz", http.StatusFound)
		case "/charts/test-chart-1.0.0.tgz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAnyClientCert}
	server.StartTLS()
	defer server.Close()

	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	cert := server.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(WithCAFile(certFile), WithRepositoryCredentials(RepositoryCredential{URL: server.URL, CertFile: certFile, KeyFile: keyFile}))
	if err != nil {
		t.Fatal(err)
	}
	for _, repoURL := range []string{server.URL, server.URL + "/mirror", mirror.URL} {
		values, err := client.GetChartValues(context.Background(), repoURL, "test-chart", "1.0.0")
		if err != nil || values != "replicas: 1\n" {
			t.Errorf("custom CA and mTLS for %s: values=%q err=%v", repoURL, values, err)
		}
	}
}

func TestHTTPDownloadExactLimits(t *testing.T) {
	archive := testChartArchive(t)
	index := createTestIndex("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		if r.URL.Path == "/index.yaml" {
			_, _ = w.Write(index)
			return
		}
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	client := newTestClient(t)
	client.options.indexMaxBytes = int64(len(index))
	client.options.chartMaxBytes = int64(len(archive))
	values, err := client.GetChartValues(context.Background(), server.URL, "test-chart", "1.0.0")
	if err != nil || values != "replicas: 1\n" {
		t.Fatalf("exact byte limits: values=%q err=%v", values, err)
	}
}
