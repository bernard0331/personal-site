# personal-site

A Genshin Impact team optimizer and a small landing page, written in Go,
with the infrastructure to run them on Google Kubernetes Engine (GKE). Everything in Google Cloud is
created by Terraform, and what runs in the cluster is described by Kustomize
manifests.

The optimizer takes a player's account and finds their strongest teams with
no character or weapon used twice. It simulates each candidate team with a
patched build of [KQM Sim](https://github.com/KQM-git/kqmsim) and then
solves the team selection exactly. See
[services/genshin-calc](services/genshin-calc) for the optimizer and
[services/genshin-web](services/genshin-web) for the site. Where a run's time goes, and what
was tried to speed it up: [docs/performance.md](docs/performance.md). Runs can
also use the player's own artifacts: [docs/real-artifacts-plan.md](docs/real-artifacts-plan.md).
To study the code and the infrastructure, start with
[docs/reading-guide.md](docs/reading-guide.md).

> The GKE environment is brought up from Terraform when I work on it and
> torn down to zero cost between sessions (switches in
> `terraform/envs/prod/switches.auto.tfvars`). Between sessions, friends use
> the same optimizer image on Cloud Run, which scales to zero. Everything
> below was run and checked on the live cluster on 2026-11-23; the scripts
> that check it are in `deploy/gke/`, and the results are in
> [docs/verification.md](docs/verification.md).

## Architecture

```
visitor ──HTTPS──▶ global external Application Load Balancer
                   (Gateway API, Certificate Manager TLS, reserved IP)
                        │ container-native load balancing (NEG)
                        ▼
   VPC "personal-site" ─ subnet: nodes / pods / services ranges
   ┌──────────────────────────────────────────────────────────┐
   │ GKE Standard, zonal, private nodes, Dataplane V2         │
   │ default-deny NetworkPolicies in every site namespace     │
   │                                                          │
   │   namespace home          namespace genshin              │
   │     home pod ──mTLS──────▶ genshin-web pod               │
   │     (Envoy)  (Cloud Service (Envoy) ── GCS FUSE ──▶ runs │
   │               Mesh, by identity)        bucket (gke/)    │
   │   identity: Workload Identity Federation (no keys)       │
   └──────────────────────────────────────────────────────────┘
        │ Private Google Access (no Cloud NAT, no internet egress)
        ▼
   Artifact Registry · Cloud Storage · Logging · Monitoring
```

### Networking

- **VPC-native cluster** on a custom-mode VPC: one subnet with secondary
  ranges for pods and Services, so every pod gets a routable VPC address.
- **Private nodes**: nodes have internal addresses only. There is no Cloud
  NAT, so pods cannot reach the internet. Private Google Access lets the nodes
  reach Google APIs (pulling images, the bucket, logs and metrics).
- **Firewall**: an explicit rule admits only Google's load balancer and
  health-check ranges (35.191.0.0/16, 130.211.0.0/22) on the app's port.
- **Dataplane V2**: GKE's eBPF dataplane, based on Cilium, which also
  enforces Kubernetes NetworkPolicies.
- **Default-deny NetworkPolicies** in every site's namespace
  ([deploy/components/network-isolation](deploy/components/network-isolation)):
  ingress is allowed only from the load balancer's ranges on the serving
  port, plus named service-to-service paths (home → genshin-web). Egress is
  allowed only to cluster DNS (kube-dns and GKE's NodeLocal DNSCache), the
  GKE metadata server (Workload Identity tokens) and private.googleapis.com.
  [deploy/gke/verify-policies.sh](deploy/gke/verify-policies.sh) checks this
  from inside the pods in 12 checks: allowed paths answer, while another
  site's pod, the Kubernetes API, other Google API addresses and unlisted
  namespaces don't.
- **Google APIs on private addresses**: a private Cloud DNS zone answers
  `*.googleapis.com` with private.googleapis.com (199.36.153.8/30). Pods'
  calls to Google APIs therefore go to four fixed addresses, reached
  through Private Google Access, and the egress policy can name them exactly.
- **Gateway API**: one shared `Gateway` (class
  `gke-l7-global-external-managed`) on a reserved global IP. Each site's
  `HTTPRoute` attaches to its HTTPS listener from its own namespace, allowed
  by a namespace label (`personal-site/gateway=true`). Plain HTTP only
  redirects to HTTPS.
- **TLS**: a Google-managed Certificate Manager certificate with load
  balancer authorization, served through a certificate map. Hostnames use
  sslip.io until a domain is bought.
- **Client IP**: behind the load balancer the visitor's address is read from
  a fixed position in `X-Forwarded-For` (`-proxy-hops`), so a forged header
  cannot bypass the per-visitor rate limits.

### Identity and storage

- **Workload Identity Federation for GKE**: the pod's Kubernetes service
  account is granted object access on the one bucket directly, as a
  `principal://` member. No Google service account keys exist anywhere.
- **Least-privilege nodes**: the nodes run as their own service account,
  which may only write logs and metrics and pull images (not the default
  Compute Engine account with Editor).
- **Cloud Storage FUSE**: the runs bucket is mounted into the pod with the
  GKE CSI driver, limited to its own folder so the GKE and Cloud Run copies
  never share data.

### Service mesh

Cloud Service Mesh (Google's managed Istio, `terraform/modules/mesh`, behind
its own `mesh_enabled` switch) adds an Envoy sidecar to every site's pods.
The landing page checks the optimizer's health in-cluster. That call travels
over mutual TLS, with each side identified by its Kubernetes service account
(SPIFFE identity).

Calls into genshin-web are allowed at two independent layers:

| Layer | Enforced by | Allows |
| :- | :- | :- |
| NetworkPolicy | Dataplane V2 (eBPF), by namespace, pod and port | pods labelled `app=home` in namespace `home`, on 8080 |
| AuthorizationPolicy ([deploy/mesh](deploy/mesh)) | the Envoy sidecar, by mTLS identity | `home/home`, plus the load balancer's ranges (its HTTPS ends at the load balancer, so it has no mesh identity) |

[deploy/gke/verify-mesh.sh](deploy/gke/verify-mesh.sh) proves both on the
live cluster:

- The sidecar's metrics show home's requests arriving over `mutual_tls`.
- A pod that passes the NetworkPolicy (namespace `home`, label `app=home`)
  but runs as the wrong service account is refused with `403 RBAC: access
  denied`.

Pods keep their direct path to Google APIs: the bucket mount starts before
the sidecar does, and those calls are already TLS.

### Self-serve sites

[tools/sitectl](tools/sitectl) is a Go CLI that adds a site behind the shared
Gateway in one command:

```bash
go run ./tools/sitectl add -name home -site www
```

It records the site in `terraform/envs/prod/services.json`, which is the one
list of sites. It also scaffolds the site's manifests: a namespace labelled
for the Gateway, a Kubernetes service account, a hardened Deployment, a
Service, a health check, an HTTPRoute, and the default-deny NetworkPolicies.

Terraform reads the same file and gives each site:

- a hostname;
- its own TLS certificate and certificate map entry;
- a firewall opening for its port;
- optionally, Workload Identity access to its own folder of the runs bucket.

`sitectl check` validates the repository against the list, for use in CI.

### Fan-out of simulations

Uncached simulations are spread over worker machines
([services/genshin-calc/fanout](services/genshin-calc/fanout)). The site
writes shards to the bucket, starts one worker per shard (its own image in
worker mode), and collects the results; whatever a worker doesn't return,
the site simulates itself. There is one launcher per platform:

| Where | Workers | Status |
| :- | :- | :- |
| Cloud Run (the live site) | a private Cloud Run service, one shard per instance, up to 24 x 8 vCPU, scales to zero | live: 4,230 quick simulations from scratch in 34-41 s (5.5-7.7 min before) |
| Cloud Run, alternative | a Cloud Run Job, one task per shard | works, but tasks waited 17-105 s to start |
| GKE | a Kubernetes Indexed Job on a tainted spot pool that autoscales from zero (`fanout_nodes`), created by the site through the API with a namespace-scoped RBAC Role, one NetworkPolicy exception for the control plane, and Pod Security Admission | built and checked offline; not yet run live |

Refined runs send each team as its own request, so a free worker takes the
next team. Measurements are in [docs/performance.md](docs/performance.md).

### Canary releases

[deploy/gke/canary.sh](deploy/gke/canary.sh) runs a new image beside the
stable one and splits new visitors between them with weighted
`backendRefs` on the HTTPRoute (Gateway API). The split happens in the
load balancer. Each run stays on the version that started it: the server
names itself in an `X-Track` header, and the page sends it back for that
run. The route matches the header exactly, because Google's load balancer
allows only one regular expression per URL map, so a cookie match can't be
used.

```bash
deploy/gke/canary.sh start <image> 10    # 10% of new visitors
deploy/gke/canary.sh weight 50
deploy/gke/canary.sh promote             # or: rollback
```

Rollback puts the base route back and deletes the canary. Promote sends
everyone to the canary while stable is replaced, so pages keep loading. See
[deploy/gke/README.md](deploy/gke/README.md).

### Alerts and dashboard

[terraform/modules/monitoring](terraform/modules/monitoring) defines Cloud
Monitoring alert policies in PromQL:

- the 5xx share of requests at the load balancer;
- p95 latency;
- container restarts.

Each one fires only once there is a minimum of traffic, and each carries a
runbook note. The module also defines a dashboard for request rate by
response class, error share, latency, and pod CPU, memory and restarts. All
of it is created and removed with the cluster.

### SLOs and error budgets

Each site has two SLOs, defined as native Cloud Monitoring objects
(`google_monitoring_custom_service` and `google_monitoring_slo`, in
[terraform/modules/monitoring/slo.tf](terraform/modules/monitoring/slo.tf))
and measured at the load balancer over a rolling 28 days:

| SLO | Target | Error budget (28 days) |
| :- | :- | :- |
| Availability: requests that are not 5xx | 99.5% | 0.5% of requests, about 3.4 hours of full outage |
| Latency: requests answered within 500 ms | 95% | 5% of requests |

Why these targets: the site runs on one spot node, which Google can take
back at any time, so 99.9% would be spent by a single node replacement.
99.5% still notices a bad release within the hour. The live p95 latency was
69 ms (genshin) and 51 ms (home), and every request is short (simulations
run in the background and the page polls), so 500 ms leaves room for a busy
node without hiding a real slowdown.

Burn-rate alerts follow the multi-window pattern from Google's SRE workbook.
A burn rate of 1 spends exactly the whole budget in 28 days. Each alert
needs a long window (is it real?) and a short one (is it still happening?):

| Alert | Burn rate | Windows | Budget spent at that rate | Severity |
| :- | :- | :- | :- | :- |
| Fast | 14.4x | 1 hour and 5 minutes | 2% per hour, all of it in 2 days | page |
| Slow | 6x | 6 hours and 30 minutes | 5% per 6 hours, all of it in under 5 days | ticket |

Each alert policy also needs at least 50 requests in its long window, so a
quiet personal site doesn't page on two failed requests. That's why the
alerts use Cloud Monitoring's `select_slo_burn_rate` conditions and not
PromQL: threshold conditions can be combined with AND in one policy, with
the traffic guard as a third condition. The dashboard shows each SLO's
compliance and its remaining error budget.

To test them, [deploy/gke/fault.yaml](deploy/gke/fault.yaml) runs
[tools/faultserver](tools/faultserver) as a broken canary that passes its
health check and answers 503 to everything else. In the live test, the
fast-burn alert opened about 6 minutes after errors began, and cleared after
the rollback ([docs/verification.md](docs/verification.md)).

### Compute

- One zonal GKE Standard cluster (the free tier covers its management fee)
  with a spot node pool, shielded nodes with secure boot, and a weekend
  maintenance window.
- The pod runs as a non-root user with all capabilities dropped and the
  default seccomp profile, with startup, readiness and liveness probes.

## Repository layout

| Path | What it holds |
| :- | :- |
| `services/genshin-calc` | The optimizer: simulation, weapon choice, exact team selection (AGPL-3.0) |
| `services/genshin-web` | The site and its JSON API, Go standard library only (AGPL-3.0) |
| `services/home` | The landing page; checks each site's health in-cluster |
| `terraform/bootstrap` | Enables APIs, creates the versioned Terraform state bucket |
| `terraform/modules/network` | VPC, subnet with pod and Service ranges, load balancer firewall rule |
| `terraform/modules/gke` | Cluster, spot node pool, node service account |
| `terraform/modules/iam` | Bucket access for the Cloud Run and Kubernetes identities |
| `terraform/modules/registry` | Artifact Registry repository with cleanup policies |
| `terraform/modules/storage` | Runs bucket with lifecycle rules |
| `terraform/modules/dns-certs` | Reserved IP, hostnames, a certificate per site and the certificate map |
| `terraform/modules/monitoring` | Alert policies (PromQL), SLOs with burn-rate alerts, and a dashboard |
| `terraform/modules/mesh` | Cloud Service Mesh (managed Istio) for the cluster |
| `terraform/modules/github-ci` | Workload Identity Federation for GitHub Actions (read-only, no keys) |
| `terraform/envs/prod` | The environment that wires the modules together (GCS backend) |
| `deploy/base`, `deploy/overlays/prod` | Kustomize manifests: Gateway, namespace, Deployment, Service, HTTPRoute, health check |
| `deploy/components/network-isolation`, `mesh` | Default-deny NetworkPolicies and mesh enrolment, included by every site |
| `deploy/mesh` | Istio AuthorizationPolicies (who may call whom) |
| `deploy/canary/genshin-web` | The canary copy of the workload and the weighted route |
| `deploy/gke/apply.sh`, `canary.sh`, `down.sh` | Render with Terraform's outputs and apply; canary releases; teardown |
| `deploy/gke/verify-*.sh` | Live checks of the NetworkPolicies and the mesh |
| `tools/sitectl` | The self-serve CLI for adding a site |
| `tools/faultserver`, `deploy/gke/fault.yaml` | A backend that only fails, for testing the alerts as a broken canary |
| `services/genshin-calc/fanout`, `tools/fanoutbench` | Spreading simulations over worker machines, and its benchmark |
| `services/genshin-calc/gear`, `tools/gearbench` | Giving characters pieces from the player's own artifacts, and its one-team bench |
| `deploy/genshin-web` | Image build (Cloud Build) and the Cloud Run deployment |

## Bringing it up and down

Set `gke_enabled = true` (and `mesh_enabled = true` for the mesh) in
`terraform/envs/prod/switches.auto.tfvars`, then:

```bash
terraform -chdir=terraform/envs/prod apply
```

```bash
deploy/gke/apply.sh <image>
```

Taking it down runs `deploy/gke/down.sh` first: it deletes the Kubernetes
resources and waits until the load balancer is gone. Then it applies with
both switches off. The full steps and the cost
are in [terraform/README.md](terraform/README.md) and
[deploy/gke/README.md](deploy/gke/README.md).

## CI

- [ci.yml](.github/workflows/ci.yml) runs Go tests, `sitectl check`,
  kubeconform on every rendered manifest, and `terraform fmt` and
  `validate`, with no cloud access.
- [plan.yml](.github/workflows/plan.yml) runs `terraform plan` against the
  real project. It authenticates through GitHub OIDC and Workload Identity
  Federation, so there are no keys. The pool accepts only this repository
  (by its numeric id) and grants read-only roles.

## Roadmap (planned, not built yet)

- A Terraforming Mars site, as a further route on the same Gateway.
- GitOps deploys with Argo CD in place of `apply.sh`.
- Identity-Aware Proxy for admin pages.

## Rules for this repository

- No project IDs, emails or secrets. Use variables and a gitignored tfvars
  file.
- No service account keys. Use Workload Identity, GitHub OIDC and application
  default credentials.
- HoYoverse's images and the KQM Sim Database cache are never committed.
