# MCP Helm Server

An MCP (Model Context Protocol) server that gives AI assistants read access to Helm repositories and charts. You do
not need Helm installed.

LLMs often invent the structure of `values.yaml` and the contents of charts. With this server, the assistant reads the
real chart instead.

The server covers Helm repositories only. To work with other Kubernetes resources, use a separate Kubernetes MCP
server.

## Features

Tools:

- **list_repository_charts** - lists the charts in a Helm repository (for an OCI registry, the chart name)
- **list_chart_versions** - lists the versions or tags of a chart
- **get_latest_version_of_chart** - returns the latest stable (non-prerelease) version of a chart
- **get_chart_values** - returns the values file of a chart, for the latest or a specific version
- **get_chart_contents** - returns the chart files (templates, values, metadata), optionally filtered by glob, for
  example `templates/**`
- **get_chart_dependencies** - returns the dependencies from `Chart.yaml`
- **get_chart_images** - renders the chart and lists the container images it uses

Other features:

- HTTP Helm repositories and OCI registries
- Private repositories and registries: basic auth, mTLS, Docker credentials and credential helpers
- Repository index caching with automatic refresh
- Optional OpenTelemetry traces, metrics and logs

### Repository types

| Repository type  | Example URL                        |
|------------------|------------------------------------|
| HTTP repository  | `https://charts.example.com`       |
| OCI registry     | `oci://ghcr.io/org/charts/mychart` |
| OCI (Docker Hub) | `oci://docker.io/library/mysql`    |

An OCI registry usually holds one chart per repository, so the chart name is part of the URL. Leave `chart_name`
empty:

```
repository_url: oci://ghcr.io/nginxinc/charts/nginx-ingress
chart_name: (empty)
```

## Try without installation

A public instance is available at <https://mcp-helm.zekker.dev/mcp>.

## Installation

### Docker

```bash
docker run -d --name mcp-helm -p 127.0.0.1:8012:8012 ghcr.io/zekker6/mcp-helm:latest -mode=sse
```

### Pre-built binary

Download a binary for your platform from the [releases page](https://github.com/zekker6/mcp-helm/releases). Example
for Linux x86_64:

```bash
latest=$(curl -s https://api.github.com/repos/zekker6/mcp-helm/releases/latest | grep 'tag_name' | cut -d\" -f4)
wget https://github.com/zekker6/mcp-helm/releases/download/$latest/mcp-helm_Linux_x86_64.tar.gz
tar axvf mcp-helm_Linux_x86_64.tar.gz
```

### Mise

```bash
mise i github:zekker6/mcp-helm@latest
```

### Go

Requires Go 1.27 or later.

```bash
go install github.com/zekker6/mcp-helm/cmd/mcp-helm@latest
```

## Usage

The server has three transport modes, set with `-mode`:

| Mode    | Transport          | Endpoint            |
|---------|--------------------|---------------------|
| `stdio` | stdin/stdout       | -                   |
| `sse`   | Server-Sent Events | `http://<addr>/sse` |
| `http`  | Streamable HTTP    | `http://<addr>/mcp` |

`-httpListenAddr` sets the listen address for `sse` and `http` (default `:8012`).

> [!WARNING]
> The `sse` and `http` modes do not authenticate MCP clients. Keep the listener private. For remote access, put an
> authenticating reverse proxy in front of it. Repository credentials do not protect the MCP endpoint.

### Flags

| Flag                        | Default | Description                                                                 |
|-----------------------------|---------|-----------------------------------------------------------------------------|
| `-mode`                     | `stdio` | Transport: `stdio`, `sse` or `http`                                         |
| `-httpListenAddr`           | `:8012` | Listen address for `sse` and `http` modes                                   |
| `-repo-index-max-age`       | `1h`    | How long to reuse a downloaded HTTP repository index. `0` downloads it on every request |
| `-repository-config`        |         | Helm `repositories.yaml` with credentials for HTTP repositories and OCI registries |
| `-registry-credentials`     |         | Docker-style credentials file for OCI registries, for example `~/.docker/config.json` |
| `-registry-plain-http`      | `false` | Use plain HTTP for OCI registries (insecure, development only)              |
| `-tls-ca`                   |         | CA certificate for HTTP repository servers                                  |
| `-tls-insecure-skip-verify` | `false` | Skip TLS verification for HTTP repositories (insecure)                      |
| `-logLevel`                 | `info`  | `debug`, `info`, `warn` or `error`                                          |

Run `mcp-helm -help` for the full list.

OCI registries are always queried live. HTTP repository indexes are cached for `-repo-index-max-age`, so new chart
versions appear without a restart.

## Private repositories

The server sends credentials only to the repositories and registries that you list.

### HTTP repositories

Use a file in the format that `helm repo add` writes to `repositories.yaml`. Your existing Helm file works.

```yaml
repositories:
- name: team-charts
  url: https://charts.example.com/team
  username: myuser
  password: mypassword
- name: internal-mtls
  url: https://charts.internal.example.com
  certFile: /certs/client.crt
  keyFile: /certs/client.key
```

```bash
chmod 600 /path/to/repositories.yaml
./mcp-helm -repository-config /path/to/repositories.yaml
```

To keep secrets out of the file, write `${NAME}` in `url`, `username`, `password`, `certFile` or `keyFile`. The
server replaces it with the environment variable `NAME` and stops at startup if the variable is not set. Helm does not
do this replacement, so use a separate file if Helm also reads it.

```yaml
repositories:
- name: project-1
  url: https://gitlab.example.com/api/v4/projects/1/packages/helm/stable
  username: ${GITLAB_USER}
  password: ${GITLAB_TOKEN}
```

An entry applies to repository URLs with the same scheme, host and port that start with its path. The longest match
wins. Credentials do not go to chart archives or redirects on other hosts.

The server rejects `pass_credentials_all`, per-entry `caFile` and `insecure_skip_tls_verify`. Use `-tls-ca` and
`-tls-insecure-skip-verify` instead.

### OCI registries

The server looks for OCI credentials in this order:

1. An `oci://` entry in the `-repository-config` file
2. The file given with `-registry-credentials`, including `credHelpers` and `credsStore`
3. `~/.docker/config.json`

```yaml
repositories:
- name: org-a-charts
  url: oci://ghcr.io/org-a
  username: robot
  password: token-for-org-a
```

`helm repo add` does not accept OCI URLs, and an `oci://` entry can break `helm repo update`. Use a separate file if
Helm also reads it. If you use a credential helper, install it where the server runs.

### Docker

```bash
docker run -d --name mcp-helm -p 127.0.0.1:8012:8012 \
  -v /path/to/repositories.yaml:/secrets/repositories.yaml:ro \
  -v ~/.docker/config.json:/secrets/registry.json:ro \
  ghcr.io/zekker6/mcp-helm:latest \
  -mode=sse -repository-config /secrets/repositories.yaml -registry-credentials /secrets/registry.json
```

### Upgrading from `-username` and `-password-file`

The flags `-username`, `-password-file`, `-tls-cert`, `-tls-key` and `-pass-credentials-all` were removed. The
server does not start if you set one of them. Move the credentials to the `-repository-config` file, or to
`-registry-credentials` for OCI registries.

## Resource limits

For a shared server, you can change the cache and download limits with environment variables. Values are in bytes.

| Variable                          | Default                              | Limit                                  |
|-----------------------------------|--------------------------------------|----------------------------------------|
| `MCP_HELM_REPO_CACHE_MAX_ENTRIES` | `16`                                 | Number of cached repository indexes    |
| `MCP_HELM_REPO_CACHE_MAX_BYTES`   | 1/16 of the memory limit, max 256 MiB | Total size of cached indexes           |
| `MCP_HELM_INDEX_MAX_BYTES`        | `33554432` (32 MiB)                  | Size of one HTTP repository index      |
| `MCP_HELM_CHART_MAX_BYTES`        | `104857600` (100 MiB)                | Size of one compressed chart archive   |
| `MCP_HELM_OCI_MAX_BYTES`          | `134217728` (128 MiB)                | Total download size of one OCI pull    |

## Observability

The server can export OpenTelemetry traces, metrics and logs over OTLP. Telemetry is off by default.

| Variable                      | Default    | Description                                                    |
|-------------------------------|------------|----------------------------------------------------------------|
| `OTEL_ENABLED`                | `false`    | Turns telemetry on                                             |
| `OTEL_EXPORTER_OTLP_ENDPOINT` |            | Collector endpoint. Required when telemetry is on              |
| `OTEL_SERVICE_NAME`           | `mcp-helm` | Service name                                                   |
| `OTEL_RESOURCE_ATTRIBUTES`    |            | Extra resource attributes, for example `deployment.environment.name=production` |

The endpoint scheme selects the protocol:

| Endpoint                        | Protocol  | TLS |
|---------------------------------|-----------|-----|
| `grpc://collector:4317`         | OTLP/gRPC | no  |
| `grpcs://otel.example.com:4317` | OTLP/gRPC | yes |
| `http://collector:4318`         | OTLP/HTTP | no  |
| `https://otel.example.com`      | OTLP/HTTP | yes |

The standard `OTEL_EXPORTER_OTLP_*` variables also work, including per-signal endpoints, headers, timeout,
compression and TLS certificates. `OTEL_EXPORTER_OTLP_PROTOCOL` and `OTEL_SDK_DISABLED` are ignored.

```bash
docker run -d --name mcp-helm -p 127.0.0.1:8012:8012 \
  -e OTEL_ENABLED=true \
  -e OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318 \
  ghcr.io/zekker6/mcp-helm:latest -mode=http
```

On `SIGTERM`, the server finishes in-flight requests and flushes telemetry. Allow at least 20 seconds for shutdown
(`terminationGracePeriodSeconds` or `docker stop -t`), or buffered telemetry is lost.
