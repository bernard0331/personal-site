#!/bin/sh
# Deploy (or update) the genshin-web Cloud Run service and the workers its
# simulations fan out to, all from the same image: the genshin-worker service
# (-worker-serve mode, the default) and the genshin-sim Cloud Run Job
# (-worker mode, the alternative).
#
# Usage: deploy/genshin-web/deploy.sh IMAGE
#   IMAGE is what build.sh printed.
#
# Settings come from the environment, never the repository:
#   PROJECT  (default: gcloud's current project)
#   REGION   (default: us-central1)
#   BUCKET   Cloud Storage bucket for runs and the cache's copy (required)
#   SA       service account the service and the job run as (default: genshin-web@PROJECT.iam.gserviceaccount.com)
#   FANOUT_SHARDS  most shard requests one batch may have open (default WORKER_MAX x WORKER_SHARDS; 0 turns fan-out off)
#   WORKER_SHARDS  shards each worker instance runs at once (default 2)
#   FANOUT_VIA     service (default) or job: which workers the site uses
#   WORKER_MAX     most worker instances at once (default 23: 23 x 8 vCPU plus
#                  the site's 8, plus 8 for a second site instance while a new
#                  revision rolls out, is Cloud Run's default 200 vCPU regional
#                  quota; with 24, a rollout right after a run failed to start)
#
# Why each setting:
#   --max-instances 1     One instance holds the run queue and the per-visitor
#                         limits in memory, so there must never be two. It also
#                         caps the bill: heavy use lengthens the queue instead.
#   --min-instances 0     No instance (and no cost) while nobody uses the site.
#   --cpu 8 --memory 8Gi  Seven simulations at once plus the server and solver;
#                         each simulation may use up to 400 MB.
#   --cpu-throttling      CPU (and billing) only while requests are in flight.
#                         Runs carry on after the request that queued them, so
#                         while one is queued or running the site keeps a
#                         request open to itself (POST /internal/hold, with a
#                         per-process token; services/genshin-web/hold.go).
#                         Idle visits then cost next to nothing; before, the
#                         CPU stayed on (and billed) ~15 min after each visit.
#   SELF_URL              The site's own URL, for those hold requests.
#   --execution-environment gen2  Needed for the Cloud Storage volume.
#   --add-volume ...      The bucket mounted at /data (runs, the cache's copy).
#   --allow-unauthenticated  The site has no sign-in; anyone with the link can use it.
#
# The worker service (genshin-worker):
#   --no-allow-unauthenticated  Private: only the service account may call it
#                         (roles/run.invoker on this service only).
#   --concurrency WORKER_SHARDS  Shards per instance at once (default 2). Each
#                         shard runs 8 simulations at once; with two, one
#                         shard's tail (its last simulations, most cores idle)
#                         overlaps the other's work. One per instance left the
#                         CPUs 60% busy while measuring (2026-11-29). Memory
#                         peaked at 9% of 4 GiB with one.
#   --min-instances 0 --max-instances WORKER_MAX  Nothing runs between batches.
#   --max WORKER_MAX      The service-level cap too: it overrides the revision's,
#                         and a stale 16 kept a 24-worker deploy at 16 (2026-11-29).
#   --cpu-boost           More CPU while an instance starts.
#   --timeout 1800        A request lasts as long as its shard (refined teams
#                         take minutes).
#
# The job (genshin-sim):
#   --cpu 8 --memory 4Gi  Eight quick simulations at once, or one refined team
#                         with all eight cores (4 GiB is Cloud Run's minimum
#                         for 8 vCPU).
#   --tasks 1 --parallelism 0  Each execution sets its own task count (one per
#                         shard); 0 runs them all at once.
#   --task-timeout 30m --max-retries 1  A failed task is retried once; the
#                         site simulates whatever never comes back itself.
#   --args=-worker=none   Run without the site's overrides, a task exits at
#                         once instead of starting a web server.
#   The service account may start it with overrides (roles/run.jobsExecutorWithOverrides
#   on this job only); it already has the bucket, where batches go under fanout/.
set -eu

IMAGE=${1:?usage: deploy.sh IMAGE}
PROJECT=${PROJECT:-$(gcloud config get-value project 2>/dev/null)}
REGION=${REGION:-us-central1}
BUCKET=${BUCKET:?set BUCKET to the Cloud Storage bucket for runs}
SA=${SA:-genshin-web@$PROJECT.iam.gserviceaccount.com}

WORKER_MAX=${WORKER_MAX:-23}
WORKER_SHARDS=${WORKER_SHARDS:-2}
# The site sends at most FANOUT_SHARDS shard requests at once, WORKER_SHARDS
# per worker instance, so it must not exceed WORKER_MAX x WORKER_SHARDS.
FANOUT_SHARDS=${FANOUT_SHARDS:-$((WORKER_MAX * WORKER_SHARDS))}
FANOUT_VIA=${FANOUT_VIA:-service}

gcloud run deploy genshin-worker \
  --project "$PROJECT" --region "$REGION" \
  --image "$IMAGE" \
  --service-account "$SA" \
  --no-allow-unauthenticated \
  --concurrency "$WORKER_SHARDS" --min-instances 0 --max-instances "$WORKER_MAX" --max "$WORKER_MAX" \
  --cpu 8 --memory 4Gi --cpu-boost \
  --timeout 1800 \
  --port 8080 \
  --args=-worker-serve,-addr=:8080,-sim=/app/kqmsim,-cpus=8

gcloud run services add-iam-policy-binding genshin-worker \
  --project "$PROJECT" --region "$REGION" \
  --member "serviceAccount:$SA" --role roles/run.invoker >/dev/null

gcloud run jobs deploy genshin-sim \
  --project "$PROJECT" --region "$REGION" \
  --image "$IMAGE" \
  --service-account "$SA" \
  --cpu 8 --memory 4Gi \
  --tasks 1 --parallelism 0 \
  --task-timeout 30m --max-retries 1 \
  --args=-worker=none

gcloud run jobs add-iam-policy-binding genshin-sim \
  --project "$PROJECT" --region "$REGION" \
  --member "serviceAccount:$SA" --role roles/run.jobsExecutorWithOverrides >/dev/null

FANOUT_STORE=""
if [ "$FANOUT_SHARDS" -gt 0 ]; then
  FANOUT_STORE="gs://$BUCKET/fanout"
fi
if [ "$FANOUT_VIA" = job ]; then
  FANOUT_LAUNCH="cloudrun:projects/$PROJECT/locations/$REGION/jobs/genshin-sim"
else
  FANOUT_LAUNCH="service:$(gcloud run services describe genshin-worker --project "$PROJECT" --region "$REGION" --format='value(status.url)')"
fi

# Empty on the very first deploy (no service yet): runs then only get CPU
# while visitors poll, until the next deploy fills it in.
SELF_URL=$(gcloud run services describe genshin-web --project "$PROJECT" --region "$REGION" --format='value(status.url)' 2>/dev/null || true)

gcloud run deploy genshin-web \
  --project "$PROJECT" --region "$REGION" \
  --image "$IMAGE" \
  --service-account "$SA" \
  --max-instances 1 --min-instances 0 \
  --cpu 8 --memory 8Gi --cpu-throttling \
  --concurrency 80 --timeout 300 \
  --execution-environment gen2 \
  --add-volume name=data,type=cloud-storage,bucket="$BUCKET" \
  --add-volume-mount volume=data,mount-path=/data \
  --port 8080 \
  --update-env-vars "FANOUT_STORE=$FANOUT_STORE,FANOUT_LAUNCH=$FANOUT_LAUNCH,FANOUT_SHARDS=$FANOUT_SHARDS,FANOUT_WORKER_CPUS=8,SELF_URL=$SELF_URL" \
  --allow-unauthenticated
