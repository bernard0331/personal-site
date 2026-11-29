# Reading guide: the Go code and the Terraform

An order to read the repository in, for someone learning how it works. Each
step says which files, what to look for, and what it connects to. Sizes are
lines of Go (tests excluded) as of 2026-11-29.

## Part 1: the Go code

The module is one `go.mod` at the root. Two programs matter:

- `services/genshin-web`: the site. A `net/http` server with a JSON API, a
  run queue, and the page (`web/`, plain JavaScript, embedded in the binary).
- `services/genshin-calc`: the optimizer as a library (its packages) and a
  command-line tool (`main.go` and the `*_cmd.go` files).

Everything the site does is calls into the `genshin-calc` packages, so read
the site first to see the flow, then each package it calls.

### 1. Follow one request through the site

| Read | What to look for |
| :- | :- |
| `genshin-web/main.go` (171) | Flags and env vars, `newEngine`, the routes (`mux.HandleFunc`), `resume`, `go eng.loop()`. The whole program is wired here. |
| `genshin-web/runs.go` (410) | `Snapshot` (what the page sends), `validate` (every check on untrusted input), `create` (POST /api/runs: validate, store, queue), `get`, `resume` after a restart and its limit. |
| `genshin-web/engine.go` (660) | `loop` takes runs off the queue one at a time; `execute` is a run: build jobs, use the cache, simulate the rest, solve. |
| `genshin-web/refine.go` (226) | The refined pass: which teams to simulate again (`candidates`), and the hand-off to own artifacts. |
| `genshin-web/gear.go` (370) | Own-artifact runs: picking contenders, `gearPass`, `gearBreakdown` (choose teams, give pieces jointly, check, repeat), `PieceView` for the page. |
| `genshin-web/hold.go` (158) | How runs keep their CPU on Cloud Run with CPU throttling: the site holds a request open to itself while runs are queued. A small, self-contained example of goroutines, channels and a mutex. |
| `genshin-web/fanout.go` (203) | The site's side of fan-out, and `serveWorker`: the same binary in worker mode. |
| Smaller: `good.go`, `limits.go`, `catalog.go`, `details.go`, `track.go` | GOOD import, per-visitor limits, the catalogue API, the Details panel, canary routing headers. |

Go ideas worth noticing here: `http.ServeMux` patterns (`"POST /api/runs"`,
`r.PathValue`), `http.MaxBytesReader` on every body, one goroutine per long
job with a buffered channel as the queue, and `sync.Mutex` around shared maps.

### 2. The optimizer, in the order a run uses it

| Read | What it does |
| :- | :- |
| `good/good.go` (329) | Reads a GOOD file as untrusted input: limits, unknown keys dropped and counted. |
| `catalog/catalog.go` (165) | Every character, weapon and set the pinned simulator knows, embedded with `go:embed`. Note `SimKey` and `ResolveCharacter` (short names such as `arle`). |
| `rotation/` (290) | Turns a rotation file (a full KQM Sim config) into one player's version of the team. `standard.go` rejects rotations built on personal artifacts. |
| `weapons/weapons.go` (432) | Which of the player's weapons each member wields, from a trial ranking instead of simulating every combination. |
| `optimizer/` (335) | The steps shared by the CLI and the site: `MakeJobs`, `BuildConfig`, `Problem` (turning results into a selection problem). |
| `coarse/` (805) | Running the simulator: `binary.go` (one process per config, memory watch, timeouts), `coarse.go` (`Run`: a worker pool over jobs, the cache key), `full.go` (the refined pass with the substat optimiser), `cons.go`. |
| `solver/` (627) | Picking the best set of teams with no character or weapon copy used twice: an exact search in Go (`solver.go`) and the same problem as an integer program for HiGHS (`highs.go` with an embedded Python helper). |

### 3. Own artifacts (`gear/`, about 2,000 lines)

Read [real-artifacts-plan.md](real-artifacts-plan.md) first: it explains the
method and why each part exists. Then:

| Read | What it does |
| :- | :- |
| `gear/gear.go` | Pieces, main-stat values by level, stat totals, editing a config's artifact lines. |
| `gear/measure.go` | The measurements: `NewPlan` (stat steps, set layouts, ER sweep), `Analyze`, the per-layout ER checks, `NewWeightsPlan` for later rounds. |
| `gear/builds.go` | Why crit isn't linear, the crit-aware value, and enumerating whole builds (and the memory bug `best` once had). |
| `gear/allocate.go` + `gear_solve.py` | The two HiGHS models: a piece-by-piece allocation and a "choose one build per character" model. |
| `gear/teams.go` | `GearTeams` (rounds per team, in batches, in parallel) and `Joint` (the chosen teams together). |
| `gear/layouts.go` | Which set layouts are worth trying, from the rotation database. |

### 4. Fan-out (`fanout/`, about 1,600 lines)

How thousands of simulations run on many machines: `fanout.go` (the
coordinator: shards, the manifest, waiting for results, splitting by
estimated time, warming), `store.go` (Cloud Storage through its JSON API, or
a directory), `launch.go` (launchers: a Cloud Run service, a Cloud Run job,
local processes), `k8s.go` (a Kubernetes Indexed Job, built but not tested
live). [performance.md](performance.md) tells the story of each change with
its measurements.

### Running the tests

`go test ./...` from the root. The tests use fakes for the simulator and the
stores, so they run in seconds; nothing simulates. `go vet ./...` and `gofmt -l .`
are what CI checks besides.

## Part 2: the Terraform

Start with [terraform/README.md](../terraform/README.md). The layout is the
usual three levels:

| Read | What it holds |
| :- | :- |
| `terraform/bootstrap/` | Run once by hand: enables the APIs and creates the bucket that holds the state for everything else (versioned). Its own state is local. |
| `terraform/envs/prod/` | The one environment. `main.tf` wires the modules together; `variables.tf` and `terraform.tfvars` (gitignored; `example.tfvars` shows the shape); `switches.auto.tfvars` turns GKE and the mesh on and off; `imports.tf` brings existing resources under Terraform; `versions.tf` pins providers and sets the GCS backend. |
| `terraform/modules/*` | One concern each, below. |

Modules, roughly in the order they depend on each other:

| Module | What it creates |
| :- | :- |
| `network` | VPC, a subnet with secondary ranges for pods and Services, the load balancer's firewall rule, private DNS for Google APIs. |
| `registry` | The Artifact Registry repository and its cleanup policies. |
| `storage` | The runs bucket and its lifecycle rules (the fan-out folder expires after a day). |
| `iam` | The site's service account and its access to the bucket, for Cloud Run and for Kubernetes (Workload Identity). |
| `gke` | The cluster (zonal, Standard), a spot node pool and the worker pool, the nodes' own service account. Behind the `gke_enabled` switch. |
| `dns-certs` | The reserved IP, a certificate per site and the certificate map for the Gateway. |
| `mesh` | Cloud Service Mesh (managed Istio) for the cluster. |
| `monitoring` | Alert policies (PromQL), the SLOs with burn-rate alerts (`slo.tf`), a dashboard, the e-mail channel. |
| `github-ci` | Workload Identity Federation so GitHub Actions can run `terraform plan` with no keys. |

Things to notice: `count` on a switch to turn a whole module off, outputs
passed between modules in `envs/prod/main.tf`, no service account keys
anywhere (Workload Identity and federation instead), and `imports.tf` for
resources made before Terraform knew them.

**Not in Terraform:** the two Cloud Run services (`genshin-web`, the site,
and `genshin-worker`, the fan-out workers) and the `genshin-sim` job are
deployed by `deploy/genshin-web/deploy.sh` with `gcloud`, which documents
every flag it sets and why. Terraform owns what they use: the bucket, the
registry, the service account and its access. Moving the services into
Terraform (`google_cloud_run_v2_service`) would be a good exercise.

## Part 3: how it runs today

- **Live:** Cloud Run only. The site scales to zero and holds its CPU only
  while serving requests or running a run; the workers scale to zero and
  start per batch. Costs per run: [deploy/genshin-web/README.md](../deploy/genshin-web/README.md).
- **GKE:** defined in Terraform and switched off; bring-up and teardown in
  the main README, live checks in [verification.md](verification.md).
- **Where each design decision is written down:**
  [real-artifacts-plan.md](real-artifacts-plan.md) (own artifacts),
  [performance.md](performance.md) (speed and its measurements),
  `deploy/genshin-web/deploy.sh` comments (Cloud Run settings),
  `terraform/README.md` (infrastructure and cost).
