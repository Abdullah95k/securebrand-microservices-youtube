# yts on the platform's Kubernetes cluster

The Helm chart for the YouTube collector (REQ-010 fix 14). Docker Compose on one server stays documented in
[docs/production-runbook.md](../../../docs/production-runbook.md); this is the cluster. Times are Iraq time.

## What runs

| Object | What | Replicas |
|---|---|---|
| `yts-worker` Deployment | The collector: leases jobs, reads YouTube through the proxies | **1**, replaced on an update (`Recreate`): each worker paces every proxy IP itself, so two would double the rate (fix 15 lifts this) |
| `yts-scheduler` Deployment | Partitions, missing jobs, metrics, capacity, archive, webhooks | 1 (no leader election yet) |
| `yts-websub` Deployment | Push notifications, with an optional Ingress on the callback's path | Off until a public HTTPS address exists (D23) |
| `yts-relay` Deployment | Publishes the outbox to the platform's Kafka: the contract's `content.*` messages (checked) and yts's `yt.*` messages, one transaction per batch (fix 12) | Off until Kafka is there (the pilot runs without it); then **1**, `Recreate` (one sends at a time) |
| `yts-migrate` Job | The migrations, a hook before every install and upgrade, then the grants for the app and read-only roles | — |
| ServiceMonitor | Scrapes `/metrics` on the worker (`:9101`), the scheduler (`:9102`) and the relay (`:9103`) | — |
| PrometheusRule | The 24 alerts of `deploy/prometheus/alerts.yml`, each with a runbook link | — |
| NetworkPolicy | In: the monitoring namespace on the ops ports. Out: DNS; HTTPS; the managed PostgreSQL and Kafka in the VPC (`10.30.0.0/16`, London) on the ports read from `platform-credentials` at install, or given in the values (`5432`, `25073`) when the chart is rendered without the cluster (Argo CD); the schema registry (namespace `platform`, `app: schema-registry`, port 8080); the proxy exits on the ports read from `proxies.yaml` at install | — |

Every pod runs as user and group 65532, never root, with a read-only root filesystem, no capabilities and no service-account
token. Probes: `/healthz` (alive) and `/readyz` (the database answers; for the worker, at least one proxy isn't quarantined; for the
relay, Kafka answers too).

## Secrets (files, never values in the chart)

| Secret | Keys | From |
|---|---|---|
| `platform-credentials` | `POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_DATABASE`, `POSTGRES_SSLMODE`, `POSTGRES_CA_CERT`, `POSTGRES_USER`/`_PASSWORD` (owner), `POSTGRES_APP_USER`/`_PASSWORD`, `POSTGRES_RO_USER`/`_PASSWORD`; `S3_ENDPOINT`, `S3_REGION`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_BUCKET_RAW`, `S3_BUCKET_MEDIA`; for the relay `KAFKA_BROKERS`, `KAFKA_USER`, `KAFKA_PASSWORD`, `KAFKA_SASL_MECHANISM`, `KAFKA_TLS`, `KAFKA_CA_CERT` | The platform |
| `proxies` | `proxies.yaml`: one proxy per line, `scheme://user:password@host:port type=isp subnet=label country=XX` | The platform |
| `yts` | `privacy_key` (required), `youtube_api_key` (optional), `websub_secret` (only with push) | The owner, below |

All are mounted as files, mode `0440` with the pod's group (`fsGroup: 65532`), which the secrets loader accepts.

### Creating the `yts` secret (the owner, once)

From a new terminal on your computer, with `kubectl` pointed at the cluster. The key is made on your computer and goes straight
into the cluster; it is never typed or pasted anywhere.

1. Make the privacy key:

```bash
(umask 077; openssl rand -hex 32 > privacy_key)
```

2. Put it in the cluster:

```bash
kubectl -n yts create secret generic yts --from-file=privacy_key=privacy_key
```

3. Keep a copy off the cluster (a password manager), then delete the local file:

```bash
rm privacy_key
```

To add the YouTube Data API key later, save it in a file named `youtube_api_key` (mode 600), add it to the secret, then delete
the file and restart the worker:

```bash
kubectl -n yts patch secret yts --type merge -p "{\"data\":{\"youtube_api_key\":\"$(base64 -w0 youtube_api_key)\"}}"
```

```bash
rm youtube_api_key
```

```bash
kubectl -n yts rollout restart deploy/yts-worker
```

## Installing and updating

The platform's pipeline builds the image and runs (the image keys are `image.repository`, and `image.digest` or `image.tag`):

```bash
helm upgrade --install yts deploy/helm/yts -n yts -f deploy/helm/yts/values-production.yaml --set image.repository=REGISTRY/yts --set image.digest=sha256:DIGEST --timeout 60m
```

The migrations run first; the services start only if they succeed. When the shared database is full, the migrations wait for a free
connection for up to 45 minutes (`migrate.waitForSlot`), logging each wait, so the `--timeout` is 60 minutes. A wrong password, or any
other error, fails at once.

## Admin commands

They run in the scheduler's container. Each command picks its own database role. For example, the cost report:

```bash
kubectl -n yts exec deploy/yts-scheduler -- ytcollect report
```

The queue, and the dead jobs:

```bash
kubectl -n yts exec deploy/yts-scheduler -- ytcollect health
```

```bash
kubectl -n yts exec deploy/yts-scheduler -- ytcollect jobs dead
```

The events waiting for Kafka, and a check of them against the platform contract (it sends nothing):

```bash
kubectl -n yts exec deploy/yts-scheduler -- ytcollect outbox
```

```bash
kubectl -n yts exec deploy/yts-scheduler -- ytcollect outbox check
```

## Values

`values.yaml` lists every setting with its default; `values-production.yaml` overrides them for production.

| Value | Production | Meaning |
|---|---|---|
| `worker.interval` | `2s` | Gap between requests on one proxy IP |
| `worker.workers` | `10` | Jobs at the same time |
| `worker.avatarWorkers` | `1` | How many of `worker.workers` download commenters' profile pictures while any are waiting, before other work; with none waiting they do other work (the owner, 25 December). Below `worker.workers`; 0 (the default): pictures wait for spare time (runbook §7) |
| `worker.channelJobs` | `3` | Most jobs at once for one channel, each on a video, post or page of its own (the owner, 25 December); part of `worker.workers`. 1 (the default): one at a time (runbook §7) |
| `worker.imagesPerMinute` | `60` | Most images a minute (thumbnails, avatars, commenters' and posts' pictures), over all proxy IPs together (the owner, 25 December). 0: only each IP's own gap (runbook §7) |
| `worker.backfillDays` | `7` (the pilot) | Days of each channel's past uploads; 365 after the pilot |
| `worker.drain` | `20s` | On shutdown, running jobs get this long; the grace period is 40 s |
| `worker.rawSample`, `worker.raw30d` | `0.01`, `true` | Raw responses kept forever, and the 30-day rest |
| `worker.rawUploads` | `2` | Raw responses uploaded at once (1 to 16). More when `yt_raw_objects_total{result="dropped"}` grows and the bucket can take more (runbook §4) |
| `worker.dbConnections` | `4` | Database connections the worker may open (4 to 8; all services share 50). More only when `yt_db_waits_total` shows that jobs wait for one (runbook §18) |
| `worker.mediaHold` | `[]` | Image kinds not downloaded for now; their jobs stay queued. `author_avatar` holds commenters' profile pictures (D-097: every commenter's, once, again only when it changes) |
| `worker.suggestedDaily` | `500` | Most new discovery candidates a day from suggested videos (the owner, 14 November); 0 turns it off, -1 removes the daily limit |
| `worker.commentCountSkip` | `false` | Clients' channels: stop a comment scan after one page when YouTube's comment count hasn't changed. Switch on only once `yt_comment_count_checks_total` shows the count keeps up (runbook §31) |
| `worker.lightCommentChecks` | `[]` | Tiers whose comment checks stop at the video's page when YouTube's comment count is that of the last full check (the owner, 29 December), for example `[A, B]`. A full check still comes at least once a day, once a week for videos over 7 days old; clients' channels are always checked in full (runbook §34) |
| `worker.commentPageNumbers` | `compare` | A video's views, likes and comment count from the page its comment check opens anyway (the owner, 26 December): `off` (the default); `compare`: only compared with the video's last reading and counted, nothing stored; `on`: stored, and the video's own refresh comes an interval later. Switch on once `yt_comment_page_compare_total` shows the numbers agree (runbook §32) |
| `worker.refreshNew`, `worker.refreshMonth` | `30m`, `6h` | How often tier A's videos are read for their views, likes and comment count: under 2 days old (`30m` or `1h`), and 7 to 30 days old (`6h`, `12h` or `24h`). Less often is the owner's decision (runbook §32). Clients' channels and streams about to start stay as they are |
| `worker.firstComments` | `0` | First read of a video over 7 days old: only this many of the newest comments, no replies; the rest later in spare time (runbook §38). `0` or at least 60. Tiers C, D and M; not clients' channels. `0`: all |
| `worker.firstLoadDays` | `0` | A new channel's past videos older than this are read in spare time (runbook §38). Same tiers. `0`: all at once |
| `worker.commentCap`, `worker.player` | `20000`, `true` | Comments per first read; the player endpoint |
| `discovery.ranked` | `false` | A channel that a candidate check accepts waits in one ranking of all accepted channels (the owner, 26 December) instead of being followed at once (runbook §35) |
| `discovery.checksPerDay` | `0` | Candidate checks a day that run ahead of older work, the most promising first, about 3 requests each; 0 to 20000. 0: they wait for spare time. Needs `discovery.ranked` |
| `discovery.followPerDay`, `discovery.followMinScore` | `0`, `0.5` | The most channels a day followed from the top of the ranking, in tier C at most, and the least follow score (0 to 1) that is followed. It pauses while there is no room for more: over 100 jobs late, over 10,000 first readings waiting, or two capacity plans in a row that slow refreshes down (runbook §35). Needs `discovery.ranked` |
| `discovery.ownerShare` | `0.5` | The share (0 to 1) of `discovery.followPerDay` for the owner's own lists (`ytcollect channels import -ranked`), best first and without the minimum, while any of them wait |
| `api.unitsPerDay` | `9500` | Most units a day of the official API for everything but searches, which Google counts apart (its allowance is 10,000). Needs `youtube_api_key` (runbook §36) |
| `api.firstLook` | `false` | A first look over the official API at the channels that wait for their check, 50 for one unit, sets the order of the checks. Needs `discovery.checksPerDay` above 0 |
| `api.channelReview` | `off` | The review of channels over the official API, about one unit each. `compare`: the 3,000 channels that the website's check decided last are reviewed too, once, and the outcomes are kept beside each other; the check decides (runbook §36). Needs `discovery.ranked` |
| `api.commentCounts` | `off` | To stay off: the official API is only for finding and reviewing channels (D-171, runbook §36). `compare`: videos' numbers over the official API before their comment checks, 50 for one unit (about 3,000 a day), and a count of whether they would have told what each check then finds. Every check still runs; nothing is stored as a reading (runbook §36) |
| `api.videoLooks` | `off` | To stay off, as above. Every held video looked at once a day over the official API, 50 for one unit, so that a removal of an older video is noticed within about a day. `compare`: only kept beside what the videos' own checks find; `on`: where the API differs, the video's own check on the website comes at once and decides (runbook §37) |
| `api.videoLookUnitsPerDay` | `9500` | Most units a day of `api.videoLooks`. Google counts them apart from `api.unitsPerDay`, with an allowance of 10,000 of their own |
| `scheduler.minStretch` | `1` | Refresh tiers C, D and M at least this many times less often (1 to 8); 1: only as much as the capacity planner needs to fit the IPs. New-upload detection and tiers A and B are never slowed |
| `scheduler.targetUse` | `0.7` (production `0.9`) | The share of the IPs' limit (0.5 to 1) that the capacity planner may fill before it refreshes tiers C, D and M less often. It changes no request's pace; the IPs the planner recommends are always counted at 0.7. The plan counts the jobs at once beside the IPs and takes the smaller (runbook §7) |
| `scheduler.fbDiscovery.enabled`, `.url`, `.dailyLimit`, `.secret.name`, `.secret.key` | `false`, `""`, `200`, `""`, `api_key` | Facebook discovery (D-065): every 10 minutes the scheduler sends the Facebook links on listed channels' About panels and descriptions to the Facebook collector at `url`, each once, at most `dailyLimit` a day (-1: no daily limit); the key is mounted from the Secret `secret.name` (key `secret.key`) |
| `scheduler.keywordList.secret`, `.key` | `""`, `keywords.tsv` | The platform's shared keyword list (contracts v1.5.0; production: the Secret `keyword-list`): mounted read-only into the scheduler at `/etc/yts-keyword-list/`, optional, and imported every 10 minutes when it changed, add-only (runbook §30) |
| `websub.enabled`, `websub.callback` | `false`, `""` | Push notifications (D23), with the public https address the hub calls |
| `websub.ingress.enabled`, `.className`, `.annotations`, `.tlsSecret` | `false`, `traefik`, `{}`, `""` | An Ingress from the callback's host and exact path to the receiver (D-090: k3s with Traefik); set `networkPolicy.ingressNamespace` to the controller's namespace (`kube-system` for k3s's own Traefik) |
| `networkPolicy.egress.fbDiscovery` | off | The Facebook collector's API when it runs in the cluster: `namespace`, `podLabels`, `port` (an https address outside it needs nothing) |
| `storage.media`, `storage.raw` | on, `fromPlatformCredentials` | The endpoint, region, buckets and keys from `platform-credentials`; media under `yts/` |
| `database.platformCredentials` | `true` | The platform's `POSTGRES_*` files, each command with its least role, over TLS |
| `relay.media.handoff`, `relay.media.kinds` | `false`, `[thumb, avatar, banner, post_image, author_avatar]` | Hand stored images of these kinds to analysis and delete them once analysed or after `relay.media.keep` (72h); `author_avatar` is commenters' profile pictures (D-097) |
| `relay.enabled`, `relay.canary` | `false`, `false` | The relay to Kafka: on once Kafka is there, with `canary` while the canary runs (D-012); `relay.batch` events per transaction (500) |
| `relay.analysis.enabled`, `relay.analysis.group` | `true`, `yts-analysis` | Read analysis's keyword variants (`analysis.keyword_variants.v1`) into the keywords (matched and searched, ambiguous ones only beside another keyword), order candidate checks by its scores (`analysis.candidate_score.v1`), and match and search its discovered keywords (`analysis.discovered_keywords.v1`) at lower trust, after the list's terms (runbook §30) |
| `relay.erasure.mode`, `relay.erasure.group` | `record`, `yts-erasure` | Erasure requests from the client service (`lifecycle.erasure.v1`, D-098): `record` keeps each request and counts what it would change, erasing nothing; `apply` deletes the account's personal data and keeps its videos, posts, comments and media under the replacement ID, then answers on `lifecycle.erasure_outcomes.v1` (the topic must exist and be writable); `off` doesn't read the topic (runbook §8) |
| `relay.accountRequests.enabled`, `.group`, `.hotMax` | `false`, `yts-requests`, `300` | Keep the channels clients watch in tier A, as the platform's account registry asks (`registry.account_request.v1`, D-088), at most `hotMax` at once, with their tabs and posts read every hour and new videos' comments every 45 minutes (runbook §31) |
| `networkPolicy.egress` | the master's ranges | The VPC for the managed services (with object storage on a port of its own, like Garage's 3900: `managedServices.cidrs` and `.ports` must include it when the chart is rendered with `helm template`), the schema registry, and the proxy exits (any address until they are bought; their ports from `proxies.yaml`) |
| `*.resources`, `*.goMemLimit` | as in `values.yaml` | Requests and limits; `GOMEMLIMIT` a little under the limit |

The chart refuses to render with more than one worker, a store switched on with a value missing, push switched on without its
address, or no image.

The database connection verifies the server: with `POSTGRES_CA_CERT`, the platform's `require` becomes `verify-full` (the
certificate against the CA, and the name against `POSTGRES_HOST`).

The platform's Prometheus picks up every ServiceMonitor and PrometheusRule, so no selector labels are needed; alerts go to the
owner's Telegram.

## Waiting for the platform

- The proxy exits' addresses, once they are bought, to narrow the proxy rule from any address to theirs.
