<!-- omit in toc -->
# Traefik Sablier Plugin

[![Go Report Card](https://goreportcard.com/badge/github.com/sablierapp/sablier-traefik-plugin)](https://goreportcard.com/report/github.com/sablierapp/sablier-traefik-plugin)
[![Discord](https://img.shields.io/discord/1298488955947454464?logo=discord&logoColor=5865F2&cacheSeconds=1&link=http%3A%2F%2F)](https://discord.gg/Gpz5ha8WWx)

<img src="./docs/assets/img/traefik.png" alt="traefik" width="200" align="right" />

Automatically start containers on demand and shut them down during periods of inactivity using [Traefik](https://github.com/traefik/traefik).

This plugin is available in the [Traefik Plugin Catalog](https://plugins.traefik.io/plugins/69104ac3b7d4dd76110a1a09/sablier).

- [Installation](#installation)
- [Prerequisites](#prerequisites)
- [Configuration](#configuration)
- [Usage](#usage)
  - [Dynamic Configuration](#dynamic-configuration)
  - [Docker](#docker)
  - [Docker Swarm](#docker-swarm)
  - [Kubernetes](#kubernetes)
- [Instance names](#instance-names)
- [Other Reverse Proxy Plugins](#other-reverse-proxy-plugins)
  - [Apache APISIX](#apache-apisix)
  - [Caddy](#caddy)
  - [Envoy](#envoy)
  - [Istio](#istio)
  - [Nginx](#nginx)
- [Sponsor](#sponsor)
- [Community](#community)
- [Support](#support)

## Installation

Add the following snippet to your Traefik static configuration:

<!-- x-release-please-start-version -->
```yaml
experimental:
  plugins:
    sablier:
      moduleName: "github.com/sablierapp/sablier-traefik-plugin"
      version: "v1.5.1"
```

Or using CLI arguments:

```yaml
--experimental.plugins.sablier.moduleName=github.com/sablierapp/sablier-traefik-plugin
--experimental.plugins.sablier.version=v1.5.1
```
<!-- x-release-please-end -->

### Yaegi v2

The plugin runs on [Yaegi v2](https://traefik.io/blog/yaegi-v2-traefik-plugins-that-behave-like-compiled-go), the plugin interpreter of Traefik v3.8. Its manifest sets `runtimeVersion: v2`, so Traefik uses Yaegi v2 whatever the `experimental.defaultRuntimeVersion` option. Nothing needs to be configured.

## Prerequisites

> [!IMPORTANT]
> The plugin requires **Traefik v3.8 or higher**. Use the plugin v1.5.1 with older Traefik versions.

> [!IMPORTANT]
> You must have a reachable instance of [Sablier](https://github.com/sablierapp/sablier) from [Traefik](https://github.com/traefik/traefik).

## Configuration

The plugin supports various configuration options to customize its behavior. All options are configured at the middleware level.


**Complete Configuration Example:**

```yaml
http:
  middlewares:
    my-sablier:
      plugin:
        sablier:
          sablierUrl: http://sablier:10000
          group: my-app-group
          sessionDuration: 1m
          keepAliveInterval: 30s
          failOpen: false
          dialTimeout: 2s
          ignoreUserAgent:
            - curl
            - "(?i)uptimerobot"
          dynamic:
            displayName: My Services
            showDetails: true
            theme: hacker-terminal
            refreshFrequency: 5s
```

| Option            | Type     | Required | Default                | Description                                                                         |
| ----------------- | -------- | -------- | ---------------------- | ----------------------------------------------------------------------------------- |
| `sablierUrl`      | string   | Yes      | `http://sablier:10000` | URL of the Sablier server API (must be reachable from Traefik)                      |
| `group`           | string   | One of `group` or `names` | -     | Group of instances to start, from the `sablier.group` label. Preferred over `names`. |
| `names`           | string   | One of `group` or `names` | -     | Comma-separated [instance names](#instance-names) to start, e.g. `whoami,nginx`. Cannot be combined with `group`. |
| `sessionDuration` | duration | No       | -                      | Duration to keep instances running after the last request (e.g., `1m`, `30s`, `2h`). When set, it also turns on the [session cache](#session-cache). |
| `keepAliveInterval` | duration | No     | -                      | How often the session is renewed while long-lived connections (SSE, WebSocket, long-polling) are open through the middleware. The plugin calls Sablier's `poke` endpoint once per interval for the whole middleware, however many connections are open; this needs Sablier v1.17.0 or later. Should be shorter than `sessionDuration`. Disabled when omitted. With the Docker provider, Sablier's [activity tracking](https://sablierapp.dev/features/activity/) is recommended instead: it renews the session from the container's own traffic. |
| `failOpen`        | boolean  | No       | `false`                | Pass requests through to the backend when Sablier is unreachable instead of returning `HTTP 500`. |
| `dialTimeout`     | duration | No       | `30s` (Go default)     | Maximum time to open a connection to Sablier. When it expires, the request fails with `HTTP 500`, or is passed through with `failOpen`. Only connecting is limited, not the request itself, so blocking requests can still wait longer. |
| `dynamic.displayName`      | string   | No       | Middleware name | Display name shown on the waiting page                                  |
| `dynamic.showDetails`      | boolean  | No       | Server default  | Show detailed information on the waiting page                           |
| `dynamic.theme`            | string   | No       | Server default  | Theme for the waiting page (e.g., `hacker-terminal`, `ghost`, `matrix`) |
| `dynamic.refreshFrequency` | duration | No       | Server default  | How often the waiting page checks if instances are ready                |
| `blocking.timeout` | duration | No       | -       | Maximum time to wait for instances to become ready |
| `ignoreUserAgent` | string or string\[\] | No     | -        | List of [Go regexp](https://pkg.go.dev/regexp/syntax) patterns. Requests whose `User-Agent` matches any pattern receive an immediate `HTTP 200` without waking the container. Can be specified as a YAML list (preferred) or as a single string (backward-compatible). Patterns are case-sensitive unless the `(?i)` flag is used. |
| `events`          | boolean  | No       | `false`                | Answers the paths that end with `/.sablier/events` with a stream of the session's state, for a waiting page. See [Events endpoint](#events-endpoint). |

The middleware uses the strategy whose options you set: `dynamic`, `blocking`, or both. When it sets neither, it uses the **auto mode** below with the defaults of both strategies, so a `group` (or `names`) is all a middleware needs:

```yaml
http:
  middlewares:
    my-sablier:
      plugin:
        sablier:
          group: my-app-group
```

`sablierUrl` defaults to `http://sablier:10000`. To use a single strategy, set one of its options, such as `dynamic.displayName` or `blocking.timeout`. On Docker Swarm and Kubernetes, where the blocking strategy has [limitations](#docker-swarm), set a `dynamic` option to keep every request on the waiting page.

### Auto mode: both strategies at once

Declare both `dynamic` and `blocking`, or neither, and the middleware picks one **per request**:

- **Browser navigations** get the **dynamic** waiting page: a page load or a link followed, top-level or in a frame.
- **Everything else** is held by the **blocking** strategy: `fetch` and XHR calls from a page already open, scripts, images and other subresources, WebSockets, and clients that are not browsers (`curl`, mobile apps, API clients).

This fixes single-page apps such as Grafana or Home Assistant behind Sablier. With the dynamic strategy alone, an open tab whose app has been stopped gets the waiting page's HTML in reply to its API calls, and breaks. In auto mode those calls wait for the app to start, while a fresh visit still shows the waiting page.

```yaml
          dynamic:
            displayName: Grafana
          blocking:
            timeout: 2m
```

A request is a navigation when its `Sec-Fetch-Mode` header is `navigate`. Every current browser sends that header (Chrome 76+, Firefox 90+, Safari 16.4+). Without it, a `GET` whose `Accept` header asks for `text/html` counts as a navigation. `keepAliveInterval` renews the session of long-lived connections with Sablier's `poke` endpoint, whatever the strategy that let them through.

### Session cache

When `sessionDuration` is set, the middleware stops asking Sablier for every request once the session is ready:

- Once Sablier says the session is ready, the requests of the next `sessionDuration / 10` (6s for `1m`) go straight to the backend, without waiting for Sablier, also while a long-lived connection (SSE, WebSocket) is open.
- Halfway through that window, a request renews the session in the background with Sablier's `poke` endpoint, which starts a new window while the session stays ready. While requests flow, the session is renewed far more often than it expires; without requests, it expires as before.
- When the backend can no longer be reached, for instance because the container was stopped, the request asks Sablier as usual: the waiting page or a redirect.
- A request with `Cache-Control: no-cache` always asks Sablier: a hard refresh (Shift + reload, Ctrl + F5), or `curl -H 'Cache-Control: no-cache'`. During a hard refresh, the browser sends it on every resource of the page too: only the page asks Sablier, and its resources, which come after it, keep the cache. A normal reload keeps the cache.

With or without `sessionDuration`, requests that ask Sablier at the same time, for instance a burst before the session is known to be ready, or several `no-cache` requests, share one call per strategy: they all get its answer. A request that goes away stops waiting, and the requests after it start a new call. The call itself goes on: a blocking call nobody waits for stays in Sablier until the session is ready or its timeout elapses.

Each response says whether its request asked Sablier, in the `X-Sablier-Session` header: `checked` when Sablier answered it, `cached` when it skipped Sablier. It shows the cache at work in the browser's developer tools.

The renewal needs Sablier v1.17.0 or later. With an older Sablier, the cache turns itself off, with one line in Traefik's logs, and every request asks Sablier. Without `sessionDuration`, there is no cache: the plugin does not know the duration Sablier then applies.

### Events endpoint

With `events: true`, the middleware answers every path that ends with `/.sablier/events` with a [Server-Sent Events](https://developer.mozilla.org/en-US/docs/Web/API/Server-sent_events) stream of the session's state. A waiting page can open it relative to its own URL (`new EventSource(".sablier/events")`), so it goes through the same router, whatever its rule. Such requests never reach the backend.

```
event: status
data: {"ready":false,"instances":[{"name":"whoami","status":"not-ready"}]}

event: status
data: {"ready":true,"instances":[{"name":"whoami","status":"ready"}]}

event: ready
data: {}
```

- The stream sends the state when it opens, then again each time Sablier reports a change of the middleware's instances, and at least every 15 seconds, until the session is ready: it then sends `ready` and ends. The page can reload on `ready`.
- Opening the stream starts the session, or renews it, as a request to the waiting page does.
- `instances` is only sent with `dynamic.showDetails: true`, as on the waiting page. Nothing else of Sablier's instance details reaches the browser.
- When the stream ends before the session is ready, the browser reconnects after 3 seconds.

It needs Sablier v1.17.0 or later (`poke`). Before v1.19.0, Sablier does not filter its events by group or names: the stream still works, and asks Sablier again on the events of other instances too. Sablier's waiting pages do not use it yet.

### Errors and logs

The plugin writes its errors to Traefik's logs, at the error level, each line starting with the middleware name (`sablier middleware "<name>": …`):

- **Sablier unreachable**: the client gets `HTTP 500` with the body `Sablier is unreachable`, or the request is passed through with `failOpen`. The log has the full error, which names Sablier's URL.
- **Error answer from Sablier**, such as a group that does not exist (404) or a blocking timeout (504): the client gets Sablier's answer, and the log has its status and detail.
- **Failed keep-alive**: the log says why, including when Sablier is older than v1.17.0 and has no `poke` endpoint.

A configuration with both `names` and `group` is refused when Traefik loads it: Sablier rejects every request that has both.

## Usage

The plugin can be configured in different ways depending on your deployment context:

- **[Dynamic Configuration](#dynamic-configuration)**: Universal approach using configuration files (works with all Traefik providers)
- **[Docker](#docker)**: Label-based configuration for Docker containers (requires Traefik v3.6.0+)
- **[Docker Swarm](#docker-swarm)**: Swarm-specific configuration with centralized middleware definition
- **[Kubernetes](#kubernetes)**: Kubernetes-native configuration using annotations and IngressRoute

Choose the section that matches your deployment environment below.

### Dynamic Configuration

> [!NOTE]
> This configuration method works with **all Traefik providers** (Docker, Swarm, Kubernetes, File, etc.).

Configure the plugin in your Traefik dynamic configuration:

```yaml
http:
  middlewares:
    my-sablier:
      plugin:
        sablier:
          sablierUrl: http://sablier:10000  # Sablier service URL (must be reachable from Traefik)
          group: my-app-group               # Group name for managing instances collectively
          sessionDuration: 1m               # Session duration before shutting down instances
          keepAliveInterval: 30s            # (Optional) Re-ping Sablier every 30s to keep long-lived connections alive
          failOpen: false                   # (Optional) Pass through when Sablier is unreachable instead of returning HTTP 500
          dialTimeout: 2s                   # (Optional) Give up connecting to Sablier after 2s instead of 30s
          # Declare `dynamic`, `blocking`, or both. With both, navigations get the
          # waiting page and every other request is held (see "Auto mode" above).
          # With neither, the auto mode is used with the defaults of both.
          ignoreUserAgent:                          # (Optional) List of regexp patterns; matching UAs are silently ignored
            - curl
            - "(?i)uptimerobot"
            - gitlab-runner

          # Dynamic strategy: displays a waiting page
          dynamic:
            displayName: My Title       # (Optional) Display name (defaults to middleware name)
            showDetails: true           # (Optional) Show details for this middleware (defaults to Sablier server settings)
            theme: hacker-terminal      # (Optional) Theme for the waiting page
            refreshFrequency: 5s        # (Optional) Refresh frequency for the waiting page

          # Blocking strategy: waits for services to start (up to the timeout limit)
          # blocking: 
          #   timeout: 1m
```

<!-- TODO: Add usage example in a route -->

### Docker

<img src="./docs/assets/img/docker.svg" alt="docker" width="100" align="right" />

> [!IMPORTANT]
> Label-based configuration requires **Traefik v3.6.0 or higher**.
> This version introduced support for non-running containers ([PR #10645](https://github.com/traefik/traefik/pull/10645)), which is essential for Traefik to register your configuration while scaled to zero.

> [!TIP]
> For a complete working example, see the [docker example](./examples/docker/).

Add the following labels to the service you want to scale on demand:

```yaml
whoami:
  image: traefik/whoami:latest
  labels:
    # Enable Sablier for this container
    - sablier.enable=true
    - sablier.group=whoami

    # Configure the Sablier middleware
    - traefik.http.middlewares.whoami-sablier.plugin.sablier.group=whoami
    - traefik.http.middlewares.whoami-sablier.plugin.sablier.sablierUrl=http://sablier:10000
    - traefik.http.middlewares.whoami-sablier.plugin.sablier.sessionDuration=1m
    - traefik.http.middlewares.whoami-sablier.plugin.sablier.dynamic.displayName=Whoami Service

    # Allow Traefik to route to non-running containers
    - traefik.docker.allownonrunning=true

    # Define Traefik routing
    - traefik.http.routers.whoami.rule=Host(`whoami.localhost`)
    - traefik.http.routers.whoami.middlewares=whoami-sablier
```

### Docker Swarm

<img src="./docs/assets/img/docker_swarm.png" alt="docker_swarm" width="100" align="right" />

> [!CAUTION]
> When using Docker Swarm, the middleware configuration **must be defined on a service scanned by Traefik that is not scaled to zero**.
> 
> This is because Traefik evicts services from its pool when scaled to 0/0, making service-level labels unavailable. 
>
> Enabling `AllowEmptyServices ` is supposed to cover this use case but this is a known issue: **[AllowEmptyServices option does not work with the Swarm provider #12196
](https://github.com/traefik/traefik/issues/12196)**

> [!TIP]
> For more on Sablier with Docker Swarm, see the [Docker Swarm provider](https://sablierapp.dev/providers/docker_swarm/) documentation.

**1. Deploy Sablier with Middleware Configuration**

Deploy Sablier as a service and define all middleware configurations on it:

```yaml
sablier:
  image: sablierapp/sablier:1.22.0
  command:
    - start
    - --provider.name=swarm
  volumes:
    - '/var/run/docker.sock:/var/run/docker.sock'
  deploy:
    labels:
      - traefik.enable=true
      # Define the Sablier middleware here
      - traefik.http.middlewares.whoami-sablier.plugin.sablier.group=my-group
      - traefik.http.middlewares.whoami-sablier.plugin.sablier.sablierUrl=http://tasks.sablier:10000
      - traefik.http.middlewares.whoami-sablier.plugin.sablier.sessionDuration=1m
      - traefik.http.middlewares.whoami-sablier.plugin.sablier.dynamic.displayName=Whoami Service
      - traefik.http.services.sablier.loadbalancer.server.port=10000
```

**2. Configure Traefik with Swarm Provider**

Enable the Swarm provider with empty services support:

```yaml
traefik:
  image: traefik:v3.8.0
  command:
    - --experimental.plugins.sablier.modulename=github.com/sablierapp/sablier-traefik-plugin
    - --experimental.plugins.sablier.version=v1.5.1 # x-release-please-version
    - --entryPoints.http.address=:80
    - --providers.swarm=true
    - --providers.swarm.refreshSeconds=1
  ports:
    - target: 80
      published: 8080
  volumes:
    - '/var/run/docker.sock:/var/run/docker.sock'
```

**3. Configure Your Service Labels**

Add labels to the service you want to scale on demand:

```yaml
whoami:
  image: acouvreur/whoami:v1.10.2
  deploy:
    replicas: 0
    labels:
      # Enable Sablier for this service
      - sablier.enable=true
      - sablier.group=my-group
      
      # Enable Traefik routing
      - traefik.enable=true
      
      # Use Swarm load balancer to prevent service eviction
      - traefik.docker.lbswarm=true
      
      # Define routing and attach the middleware
      - traefik.http.routers.whoami.rule=Host(`whoami.localhost`)
      - traefik.http.routers.whoami.middlewares=whoami-sablier@swarm
      - traefik.http.routers.whoami.service=whoami
      - traefik.http.services.whoami.loadbalancer.server.port=80
```

**⚠️ Limitations**

- The [blocking strategy](https://docs.sablier.app/strategies#blocking-strategy) cannot be used reliably due to how Traefik handles service eviction with empty pools
- Middleware configuration must be centralized on the Sablier service to remain accessible when services are scaled to 0

### Kubernetes

<img src="./docs/assets/img/kubernetes.png" alt="kubernetes" width="100" align="right" />

⚠️ **Limitations**

- Traefik evicts services from its pool when no endpoints are available. Enable [`allowEmptyServices`](https://doc.traefik.io/traefik/providers/kubernetes-ingress/#allowemptyservices) to prevent this.
- The blocking strategy is not yet supported due to Traefik's pod IP handling.

See the [Kubernetes provider](https://sablierapp.dev/providers/kubernetes/) documentation, and the [code-server on Kubernetes with Traefik](https://sablierapp.dev/guides/code-server-traefik-kubernetes/) guide for a complete example.

## Instance names

Set either `group` or `names`, not both: Sablier rejects a request that sets both.

`names` targets instances by the name Sablier gives them, which depends on its provider:

- **Docker:** the container name, e.g. `whoami`. Compose names containers `<project>-<service>-<index>` unless `container_name` is set.
- **Docker Swarm:** the service name, e.g. `mystack_whoami`.
- **Kubernetes:** `<kind>_<namespace>_<name>_<replicas>`, e.g. `deployment_default_whoami_1` for a Deployment named `whoami` in the `default` namespace, started with 1 replica. `<kind>` is `deployment`, `statefulset` or `cnpgcluster`. Sablier's `--provider.kubernetes.delimiter` option replaces `_`.

```yaml
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: sablier-whoami
  namespace: default
spec:
  plugin:
    sablier:
      sablierUrl: http://sablier:10000
      names: deployment_default_whoami_1
      sessionDuration: 1m
      dynamic:
        displayName: Whoami
```

Prefer `group`: a name ties the middleware to the workload's kind, namespace and replica count, while a group only needs the `sablier.group` label on each workload. See [Kubernetes instance names](https://sablierapp.dev/providers/kubernetes/#instance-names) in the Sablier documentation.

## Other Reverse Proxy Plugins

### Apache APISIX

<img src="./docs/assets/img/apacheapisix.png" alt="Apache APISIX" width="100" align="right" />

Sablier integrates with Apache APISIX through a Proxy-WASM plugin, enabling dynamic scaling for your services.

**Quick Start:**
1. Install the Sablier Proxy-WASM plugin
2. Configure APISIX routes with Sablier plugin settings
3. Define your scaling labels on target services

📚 **[Full Documentation](https://github.com/sablierapp/sablier-proxywasm-plugin)** | 💻 **[Plugin Repository](https://github.com/sablierapp/sablier-proxywasm-plugin)**

---

### Caddy

<img src="./docs/assets/img/caddy.png" alt="Caddy" width="100" align="right" />

Sablier provides a native Caddy module for seamless integration with Caddy v2.

**Quick Start:**
1. Build Caddy with the Sablier module using `xcaddy`
2. Add Sablier directives to your Caddyfile
3. Configure dynamic scaling rules

📚 **[Full Documentation](https://github.com/sablierapp/sablier-caddy-plugin)** | 💻 **[Plugin Repository](https://github.com/sablierapp/sablier-caddy-plugin)**

---

### Envoy

<img src="./docs/assets/img/envoy.png" alt="Envoy" width="100" align="right" />

Sablier integrates with Envoy Proxy through a Proxy-WASM plugin for high-performance dynamic scaling.

**Quick Start:**
1. Deploy the Sablier Proxy-WASM plugin
2. Configure Envoy HTTP filters
3. Set up scaling labels on your workloads

📚 **[Full Documentation](https://github.com/sablierapp/sablier-proxywasm-plugin)** | 💻 **[Plugin Repository](https://github.com/sablierapp/sablier-proxywasm-plugin)**

---

### Istio

<img src="./docs/assets/img/istio.png" alt="Istio" width="100" align="right" />

Sablier works with Istio service mesh using the Proxy-WASM plugin for intelligent traffic management.

**Quick Start:**
1. Install the Sablier Proxy-WASM plugin in your Istio mesh
2. Configure EnvoyFilter resources
3. Annotate your services with Sablier labels

📚 **[Full Documentation](https://github.com/sablierapp/sablier-proxywasm-plugin)** | 💻 **[Plugin Repository](https://github.com/sablierapp/sablier-proxywasm-plugin)**

---

### Nginx

<img src="./docs/assets/img/nginx.svg" alt="Nginx" width="100" align="right" />

Sablier integrates with Nginx through a WASM module, bringing dynamic scaling to your Nginx deployments.

**Quick Start:**
1. Build Nginx with WASM support
2. Load the Sablier Proxy-WASM plugin
3. Configure Nginx locations with Sablier directives

📚 **[Full Documentation](https://github.com/sablierapp/sablier-proxywasm-plugin)** | 💻 **[Plugin Repository](https://github.com/sablierapp/sablier-proxywasm-plugin)**

## Sponsor

If you find Sablier valuable and want to support its development, please consider sponsoring the project:

💖 **[Sponsor on GitHub](https://github.com/sponsors/acouvreur)** - Your sponsorship helps keep this project maintained and actively developed

Your support helps:
- Keep the project maintained and up-to-date
- Dedicate more time to bug fixes and new features
- Improve documentation and examples
- Support the broader open-source ecosystem

Every contribution, no matter the size, makes a real difference. Thank you for considering! 🙏

## Community

Join our Discord server for discussions and support:

[![Discord](https://img.shields.io/discord/1298488955947454464?logo=discord&logoColor=5865F2&cacheSeconds=1&link=http%3A%2F%2F)](https://discord.gg/Gpz5ha8WWx)

## Support

This project is maintained by a single developer in their free time. If you find Sablier useful, here are some ways you can show your support:

⭐ **Star the repository** - It helps others discover the project and motivates continued development

🤝 **Contribute** - Pull requests are always welcome! Whether it's:
- Bug fixes
- New features
- Documentation improvements
- Test coverage

📚 **Share your usage** - We'd love to see how you're using Sablier! Consider:
- Opening a discussion to share your setup
- Contributing examples of your deployment configurations
- Writing a blog post or tutorial

💬 **Engage with the community** - Ask questions, report issues, or help others in [discussions](https://github.com/sablierapp/sablier/discussions)

Every contribution, no matter how small, makes a difference and is greatly appreciated! 🙏

For detailed support options, see [SUPPORT.md](SUPPORT.md).
