# Performance notes

Where a run's time goes, and what was tried to make it faster. Measured on
the owner's laptop (Intel i5-8257U, 4 cores, 8 threads) and from Cloud Run's
logs, 2026-11-25.

## Where the time goes

**Quick run** (4,230 simulations at 15 iterations on the owner's account):

| | Time |
| :- | :- |
| From scratch, Cloud Run (8 vCPU) | 5 min 32 s to 7 min 43 s |
| From scratch, laptop (8 threads) | 5 min 46 s |
| Everything cached, Cloud Run | 35 to 39 s (the solve and its confirmation rounds) |

So about 90% of a run from scratch is simulating. Starting a simulator
process costs about 0.06 s, 20-28% of a 15-iteration simulation (each
iteration takes 8-18 ms on one core); the system time for spawning
processes was another 9%. Simulating in one long-lived process would save at
most about a quarter.

**Refined run** (per team, one core):

| Step | Time | Share |
| :- | :- | :- |
| KQM Sim's substat optimiser | 44-125 s | about 85% |
| Final simulation, 1,000 iterations | 11-23 s | about 15% |

A light run on Cloud Run (18 teams) took 2 min 59 s.

## What was tried

| Change | Result | Kept? |
| :- | :- | :- |
| Final simulation at 250 iterations (500 for thorough) instead of 1,000 | 11 teams' final simulations: 42.9 s → 11.4 s (500: 19.1 s); about 11% off a light or standard run, 8% off thorough. Standard error of DPS rises from a median 0.08% to 0.15% (0.11% at 500), below the optimiser's own run-to-run variation | yes |
| Optimiser without its fine-tune step (`fine_tune=0`) | 44% less optimiser time, but DPS fell on 14 of 16 teams: median -0.64%, and -8%, -10% and -32% on three. Two default runs of the same team differ by at most 0.9% | no |
| Each optimiser on all 8 threads instead of one | about 10% slower (8 and 11 teams), 4x the memory per process | no |
| 4 optimisers on 2 threads each instead of 8 on one | the same wall time (239 s for 11 teams) | no |

The optimiser itself scales well (one team: 44.3 s on one core, 10.7 s on
four), but on a busy machine one core per team already keeps every core
working. A run's wall time is set by its slowest teams; spreading teams over
more machines is what shortens it.

The optimiser's internal simulations don't follow the config's iteration
count, and it rejects a `sim_iter` option, so there is nothing to tune there.

## Fan-out to worker machines (2026-11-26)

Simulations that aren't cached go to workers on other machines
([services/genshin-calc/fanout](../services/genshin-calc/fanout)): the site
splits them into shards in the bucket, each worker (the site's own image,
8 vCPU) simulates one, and the site collects the results. Quick batches of
200 or more go out in shards of at least 100; every refined team is its own
shard. Timed with [tools/fanoutbench](../tools/fanoutbench), 4,230 quick
simulations from scratch at 15 iterations:

| Workers | How they start | Total | Of which |
| :- | :- | :- | :- |
| 1 (the site alone, before) | — | 5 min 32 s to 7 min 43 s | |
| 8 | Cloud Run Job, one task per shard | 43 s to 2 min 14 s | tasks waited 17-105 s to start, then simulated in 10-15 s |
| 16 | Cloud Run Job | 1 min 14 s to 2 min 6 s | tasks waited 53-100 s |
| 8 | Cloud Run service, one request per instance | 41-45 s | |
| 16 | Cloud Run service | 34-41 s | about 20 s of it is instances starting and simulating; the rest uploading shards and noticing results |

A Job's tasks all start together, after a delay that varies run to run and
dwarfs the work, so the site uses a private worker service (concurrency 1,
scales to zero) and keeps the Job as an option (`FANOUT_VIA=job`). A burst of
requests can outrun instance start-up; Cloud Run then answers 429 or 500 ("no
available instance"), and the launcher asks again every 1-2 s.

Through the live site, an uncached quick run on the owner's account took
about 1.5 minutes from submit to teams, solve included (42 s of fan-out, on
the Job).

**Refined teams** (37 teams, 250 iterations, KQM standard substats):

| Shards | Total |
| :- | :- |
| 16 fixed shards, site run | 4 min 1 s (workers busy 54-238 s: some drew three slow teams) |
| 16 fixed shards, benchmark | 1 min 55 s |
| One per team (37), benchmark, same teams | 1 min 44 s (each team 25-60 s on 8 cores) |

A refined run is now bounded by its slowest team on one 8-vCPU instance (the
most Cloud Run gives one instance) plus start-up. 16 instances of 8 vCPU plus
the site fit Cloud Run's default regional quota of 200 vCPU; more workers
need a quota increase.

**GKE** (built 2026-11-26, not yet run live): workers are an Indexed Job on
a spot pool of c2d-highcpu-8 nodes that autoscales from zero. The project's
Compute Engine quota (32 vCPU in all regions) leaves room for 3 such workers,
against 16 on Cloud Run, and the cluster autoscaler takes 1-2 minutes to add
a node from zero. So it is expected to be slower: by estimate about 40-50 s of
simulating for the quick batch above and 6-7 minutes for the 37 refined teams.

**Refined runs after the fix (2026-11-26):** the first live standard run (129
teams) took 29 minutes. The launcher sent 64 shards at once to 16 workers;
Cloud Run turned most away with a plain HTML 500, which the retry didn't
recognise, so the site simulated about 105 teams itself. Now at most one
request per worker instance is open (the rest wait on the site), any Cloud
Run rejection is retried, and each team is its own shard. The same kind of
run (top-1% artifacts, nothing refined cached) then took **6 min 19 s**: 129
teams in 5 min 41 s, 26 s per team at the median and 190 s for the slowest,
about 33,000 vCPU-seconds of worker time (about $0.85).

Refined runs now have one level (standard) instead of light, standard and
thorough (owner, 2026-11-26).

## Own-artifact gearing (2026-11-29)

One run with the owner's 736 artifacts, 30 contender teams, 24 workers:

| Stage | Simulations | Time |
| :- | -: | -: |
| Round 1: stat values, layouts, ER sweeps | 5,702 | 8 min 52 s |
| Round 1: each layout's ER floor | 3,246 | 2 min 46 s |
| Round 1: allocation (site, in parallel) | | 1 min 7 s |
| Round 1: check | 30 | 44 s |
| Round 2: stat values of changed teams | 1,350 | 3 min 43 s |
| Round 2: allocation and check | 30 | 2 min |
| Four breakdowns: joint allocation and checks | about 60 | 4 min 20 s |
| **Total on top of the refined run** | | **23 min 35 s** |

The first version would have taken about an hour (three full rounds, one
team's allocation at a time) and never finished: it ran out of memory.

Workers: the worker service had a service-level instance cap of 16 left from
the 8-or-16 tests, and it overrides the revision's `--max-instances`, so a
24-worker deploy ran 16 and Cloud Run turned about 500 shard requests away.
`deploy.sh` now sets both. Measuring batches are now cut into small shards
(about 24 simulations each) that workers take as they free up, like refined
batches. With 24 workers the workers' CPUs were about 60% busy while
measuring, so there is still time lost inside each shard.

### Inside the shards (2026-11-29, later)

Round 1's measuring batch on 24 workers spent its time like this: workers'
CPUs were 60% busy while their shards ran 81% of the time. A shard is 8
simulations at once from a queue, so the idle time was each shard's tail
(the last few simulations running with most cores idle), the gaps between
shards, and Cloud Run starting 10 of the 24 workers about 2 minutes late.
Three changes, none of which changes a result:

- **Two shards per worker at once** (`--concurrency 2`, `FANOUT_SHARDS` 48):
  one shard's tail overlaps the other's work. Memory: 9% of 4 GiB with one.
- **Shards split by estimated time, longest first** (`fanout.split`, cost =
  iterations): every shard about the same work, short simulations last.
- **Workers warmed when an own-artifact run starts** (`Coordinator.Warm`,
  worker `POST /warm`, held 20 s and sent again; the first batch stops it).

| Stage | Before | After |
| :- | -: | -: |
| Round 1 measuring (5,702) | 8 min 52 s | 8 min 2 s |
| Round 1 ER floors (3,246) | 2 min 46 s | 2 min 31 s |
| Round 2 measuring (1,350) | 3 min 43 s | 4 min 0 s |
| Own artifacts in total | 23 min 35 s | 21 min 54 s |

Workers' CPUs were 70-77% busy while measuring (from about 60%). Warming
started instances at the run's first second, but Cloud Run still took about
3 minutes to reach 24 (14 at once) and turned many warm requests away while
it scaled, so warming only moved the ramp about 80 s earlier. Fixed seeds:
the highest-total breakdowns came out identical; the best-weakest-team ones
kept the same weakest team, with other teams' pieces differing (any
allocation that keeps the weakest team is equally good to the solver).

### Fewer iterations for the stat values (2026-11-29)

Gearing's stat-value and layout measurements were tried at 1,000, 500 and
300 iterations on the owner's account (checks stay at 1,000, so shown DPS is
as accurate either way). Each team's kept answer, against 1,000:

| | 500 | 300 |
| :- | -: | -: |
| Gearing 30 contenders (1,000: 20 min 29 s) | 16 min 48 s | 13 min 8 s |
| Teams at exactly the same DPS | 21 of 30 | 18 of 30 |
| Worst team | -1.4% | -5.9% (Skirk, Vodyanitsa, Escoffier, Furina: a chosen team) |
| Mean | +0.14% | -0.09% |

500 is the default (`gear.Settings`); `GEAR_ITERATIONS` overrides it on the
site. At 300 the values are too noisy for round 2 to find its gains: the
team that lost 5.9% is the one round 2 lifted 6.2% at 1,000.

Round 2 (re-measuring stat values at round 1's build) was kept: against
round 1 it was better for 13 teams and worse for 15 (each team keeps its
better round), but its gains fell on chosen teams (+6.2%, +4.0%, +2.0%).

A full own-artifact run at 500 (cached quick and refined passes):
**19 min 7 s** from start to done: 1.5 min of cached passes, gearing
14 min 10 s, the four breakdowns 3 min 33 s. All four finished, no piece
used twice. Breakdowns against the 1,000 run: +4.0%, -0.6%, +1.6%, +0.0%;
best-weakest-team totals vary a few percent between runs at the same
setting (see the tie note above), so per-team numbers are the better guide.

### The site's CPU, and a last full run (2026-11-29)

The site now runs with CPU throttling and holds a request to itself while a
run is queued or running (`services/genshin-web/hold.go`): a cached refined
run left unpolled finished in 34 s (29 s with the CPU always on), and a full
own-artifact run polled every 2 minutes finished in 20 min 2 s. Idle visits
no longer keep 8 vCPU billing for about 15 minutes.

Progress-only status changes are now saved to the bucket at most every 5 s
(state changes at once): gearing reported progress faster than Cloud
Storage's one write a second per object, which showed as hundreds of
throttled retries in the site's logs per run.
