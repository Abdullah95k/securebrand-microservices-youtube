# Production runbook

How to set up and run the collector on a production server, and the everyday tasks: channels, keywords, erasure requests,
backups, the archive, webhooks and updates. Phase 0 has its own runbook ([phase0-runbook.md](phase0-runbook.md)). On the platform's
Kubernetes cluster, the Helm chart replaces Docker Compose: see [deploy/helm/yts/README.md](../deploy/helm/yts/README.md).

Times on the server are UTC. Iraq time is UTC+3.

## What runs

Everything is in one Docker Compose stack ([deploy/compose/docker-compose.yml](../deploy/compose/docker-compose.yml)):

| Service | What it does |
|---|---|
| `postgres` | The database |
| `migrate` | Creates or updates the tables, then stops. The other services wait for it |
| `scheduler` | Maintenance: partitions, missing jobs, the daily privacy audit, the archive, capacity, keyword suggestions, metrics, outgoing webhooks, the hourly copy of the suppression list |
| `worker` | The collector: reads YouTube through the proxies |
| `backup` | A database dump every 24 hours; dumps older than 30 days are deleted from the server |
| `prometheus`, `alertmanager` | Metrics and alerts. They listen on 127.0.0.1 only |
| `websub` | Push notifications. Off until there is a public subdomain (D23) |

Files on the server:

| Path | What |
|---|---|
| `/etc/securebrand-youtube/` | Secret files and settings, each `chmod 600`. Mounted read-only into the containers |
| `/var/lib/securebrand-youtube/backups/` | Database dumps and the suppression-list copy |
| `/var/lib/securebrand-youtube/debug/` | Scrubbed page skeletons from parse failures (no personal data) |
| `/var/lib/securebrand-youtube/objects/` | Images and archive files, if you use a local folder instead of object storage |

## 1. What you need first

- A server. The Compose file is sized for a small machine: 4 vCPU and 16 GB of memory. Step 5 says what to change for a bigger one.
  (Production itself runs on the platform's Kubernetes cluster; this Compose stack is for a single server.)
- Ubuntu 24.04 with root access over SSH.
- The proxy list (plan §7.3), in the same format as in Phase 0.
- Optional: the YouTube Data API key, object storage (bucket and access keys), and webhook receivers.
- Phase 0 results: the safe request gap per IP (E1) goes into the worker's `-interval` (step 5).

## 2. Install Docker and get the code

1. Log in to the server:

```bash
ssh root@SERVER_IP
```

2. Install Docker:

```bash
curl -fsSL https://get.docker.com | sh
```

3. Get the code:

```bash
git clone https://github.com/Abdullah95k/securebrand-microservices-youtube.git ~/securebrand-microservices-youtube
```

## 3. Create the secret files

Nothing secret goes into the repository, the image or a chat. Each file is readable only by its owner.

**On the platform's cluster** (REQ-010 fix 17) the database settings come instead from the platform's credentials, one file per
value (`POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_DATABASE`, `POSTGRES_SSLMODE`, then the user and password of each role). Point
`YT_POSTGRES_DIR` at the folder they are mounted in. Each command then uses the least role it needs:

| Role | Commands |
|---|---|
| Owner (`POSTGRES_USER`) | `migrate`, `scheduler`, `archive`: they change the tables (monthly partitions, the archive) |
| App (`POSTGRES_APP_USER`) | the worker, the push receiver, and the admin commands that change data |
| Read-only (`POSTGRES_RO_USER`) | `report`, `health`, `erasures`, `export` (the app role if there is no read-only one) |

`migrate` grants the app role row access (never the schema) and the read-only role `SELECT`, also for tables made later. The
connection must use TLS (`require`, `verify-ca` or `verify-full`). With the server's CA (`POSTGRES_CA_CERT`, the platform's key),
`require` becomes `verify-full`: the certificate is checked against the CA and the name against `POSTGRES_HOST`. A plain connection
to another machine is refused. The steps below are for one server with Docker Compose, which keeps
the single `database_url` file.

1. Create the folders:

```bash
install -d -m 700 /etc/securebrand-youtube /var/lib/securebrand-youtube /var/lib/securebrand-youtube/backups
```

2. Create the database password. The Postgres container reads it as user 999, so that user owns the file:

```bash
openssl rand -hex 24 > /etc/securebrand-youtube/postgres_password
```

```bash
chown 999:999 /etc/securebrand-youtube/postgres_password && chmod 600 /etc/securebrand-youtube/postgres_password
```

3. Create the database address the services use. It contains the password, so it's made on the server and never typed out:

```bash
printf 'host=postgres port=5432 user=ytcollect dbname=ytcollect sslmode=disable password=%s\n' "$(cat /etc/securebrand-youtube/postgres_password)" > /etc/securebrand-youtube/database_url
```

```bash
chmod 600 /etc/securebrand-youtube/database_url
```

4. Create the privacy key. It makes the keyed hashes of the suppression list:

```bash
(umask 077; openssl rand -hex 32 > /etc/securebrand-youtube/privacy_key)
```

> **Back up the privacy key now, somewhere off this server** (a password manager). Without it, the suppression list can't be
> checked, so erased people and channels could be collected again. Never paste it into a chat or ticket.

5. Add the proxies, one per line: `http://user:password@IP:PORT type=isp subnet=label country=XX`. `type` is `dc`, `isp` or `res`;
   `subnet` is optional (proxies with the same label rest together); `country` is the exit's two-letter ISO code (`IQ`, `DE`…), used
   for the platform's `exit_country`. A provider's plain `HOST:PORT:USER:PASS` line works too (read as http). An exit is its login
   and address, so two logins on one host and port are two exits, each its own subnet group unless labelled. Since 14 November an
   exit's ID includes its login, so the IDs of exits listed before changed once, and quarantines saved before then no longer apply:

```bash
nano /etc/securebrand-youtube/proxies.txt
```

```bash
chmod 600 /etc/securebrand-youtube/proxies.txt
```

6. Optional: add the YouTube Data API key (discovery uses it for priority keywords, within the daily quota):

```bash
nano /etc/securebrand-youtube/youtube_api_key
```

```bash
chmod 600 /etc/securebrand-youtube/youtube_api_key
```

## 4. Storage for images and the archive

Thumbnails, avatars, banners and the archive (history older than 12 months) need storage. Without a settings file, both are off
and everything else works.

**While the object storage is off or refuses everything** (no answer, a cut connection, HTTP 5xx, 429 or 403), pictures wait and are
tried again after 2, 4, 8 minutes and so on, up to 6 hours. Since January 2027 none of these failures counts towards a job's limit
(5 for pictures), so none is given up. Videos, comments and everything else go on. Nothing needs doing once it is back.

**Option A: object storage** (recommended: Hetzner Object Storage or DigitalOcean Spaces). Create a private bucket and an access key
pair in the provider's console. Then:

1. Save the two keys, each in its own file:

```bash
nano /etc/securebrand-youtube/s3_access_key
```

```bash
nano /etc/securebrand-youtube/s3_secret_key
```

```bash
chmod 600 /etc/securebrand-youtube/s3_access_key /etc/securebrand-youtube/s3_secret_key
```

2. Create the settings file, with your endpoint, region and bucket (this example is Hetzner's Falkenstein region):

```bash
nano /etc/securebrand-youtube/storage.json
```

```json
{"type": "s3", "endpoint": "https://fsn1.your-objectstorage.com", "region": "fsn1", "bucket": "securebrand-youtube",
 "access_key_file": "/etc/securebrand-youtube/s3_access_key", "secret_key_file": "/etc/securebrand-youtube/s3_secret_key"}
```

For DigitalOcean Spaces the endpoint is like `https://fra1.digitaloceanspaces.com` and the region is `fra1`.
The endpoint must use https, except on this machine or for a service inside the cluster (a host ending in `.svc` or
`.svc.cluster.local`, like the new server's Garage at `http://s3.data.svc:3900`).

**Option B: a local folder** (fine to start with; the files grow with the data):

```bash
echo '{"type": "dir", "dir": "/var/lib/securebrand-youtube/objects"}' > /etc/securebrand-youtube/storage.json
```

**Raw responses** (REQ-010 fix 8, the owner's decision 3). With a second settings file, the worker keeps every page and API answer
it reads, gzipped, with the parser version. Images are left out: they are media.

- Under `yts/keep/`, kept forever: every failure (a block, an error page, an answer that isn't JSON, a page the parsers couldn't
  read) and a random 1% of the rest (`-raw-sample`).
- Under `yts/30d/`: everything else. Give the bucket a rule that deletes objects under `yts/30d/` after 30 days. yts deletes no
  raw file for age; it rewrites or deletes only the `keep/` files naming an erased account (section 8). `-raw-30d=false` writes
  only the `keep/` part.
- Each answer's reference (`raw_ref`, such as `s3://BUCKET/yts/keep/2026/11/06/browse/….json.gz`) goes into `parse_failures`, and
  later into each event's provenance.
- The traffic is about the same as the proxy traffic (`yt_raw_bytes_total` counts it).
- When the bucket is slower than the worker, answers are dropped rather than holding up collection:
  `yt_raw_objects_total{result="dropped"}` counts them. `worker.rawUploads` (2 by default, 1 to 16; `-raw-uploads`) is how many are
  uploaded at once. Raise it when dropped ones keep coming and the bucket itself is not the slow part.

1. Create a private bucket for raw responses, separate from the media bucket, and give it the 30-day rule above. Its key needs to
   write, read, list and delete objects under `yts/`: erasures rewrite the files naming an erased account (section 8).
2. Create its settings file, in the same format as `storage.json` (your endpoint, region and bucket):

```bash
nano /etc/securebrand-youtube/raw_storage.json
```

```json
{"type": "s3", "endpoint": "https://fsn1.your-objectstorage.com", "region": "fsn1", "bucket": "securebrand-youtube-raw",
 "access_key_file": "/etc/securebrand-youtube/s3_access_key", "secret_key_file": "/etc/securebrand-youtube/s3_secret_key"}
```

3. Restart the worker. Its start-up log says `raw responses kept` with the bucket. Without the file it says
   `no raw bucket configured`, and nothing raw is kept.

```bash
docker compose restart worker
```

## 5. Start the stack

1. Check the worker's request gap. The Compose file starts at `-interval "2s"` under `worker`: Phase 0 (E1) found every page type
   clean down to 1 request per second per IP, except the player, which the collector asks only when it adds something. If the
   alerts show blocks, raise it (for example to `"3s"`).

   **Sizes.** Every container has a memory limit (`mem_limit`, with `memswap_limit` the same, so no swap), a CPU limit and a process
   limit. A runaway process is stopped alone and never takes the machine down. For 4 vCPU and 16 GB:

   | Container | Memory | CPU |
   |---|---|---|
   | postgres | 8 GB | 2 |
   | worker | 1 GB (`GOMEMLIMIT` 850 MiB) | 1.5 |
   | scheduler | 1 GB (`GOMEMLIMIT` 850 MiB) | 1 |
   | prometheus | 1 GB | 0.5 |
   | backup | 512 MB | 0.5 |
   | migrate, websub | 256 MB each | 0.5 |
   | alertmanager | 128 MB | 0.25 |

   That is about 12 GB in all, leaving 4 GB to the system. **On a bigger machine**, raise Postgres first:
   - `mem_limit` and `memswap_limit` to about half the machine's memory;
   - `shared_buffers` to a quarter of that limit;
   - `effective_cache_size` to three quarters of it.

   For example, on 64 GB: a 32 GB limit, `shared_buffers=8GB`, `effective_cache_size=24GB`, `maintenance_work_mem=2GB` and
   `max_wal_size=8GB`.

   If a worker is killed for memory (`docker compose ps` shows it restarting, and `docker inspect` shows `OOMKilled`), raise its
   limit and `GOMEMLIMIT` together, keeping `GOMEMLIMIT` about 15% below the limit:

```bash
nano ~/securebrand-microservices-youtube/deploy/compose/docker-compose.yml
```

2. Give the collector its files. Its containers run as user 65532, never as root (REQ-010 fix 13), so that user owns the secret
   files and the data folder. Postgres keeps its own password file (user 999). Run this again after adding a file to
   `/etc/securebrand-youtube`:

```bash
chown -R 65532:65532 /etc/securebrand-youtube /var/lib/securebrand-youtube && chown 999:999 /etc/securebrand-youtube/postgres_password
```

3. Go to the Compose folder:

```bash
cd ~/securebrand-microservices-youtube/deploy/compose
```

4. Build the image:

```bash
docker compose build
```

5. Start everything:

```bash
docker compose up -d
```

6. Check that the services are running. `migrate` shows `Exited (0)`, which is correct:

```bash
docker compose ps -a
```

7. Look at the latest log lines:

```bash
docker compose logs --tail 50 scheduler worker
```

8. Add a shortcut for admin commands. `ytc` runs one `ytcollect` command in a fresh container:

```bash
echo "alias ytc='docker compose -f $HOME/securebrand-microservices-youtube/deploy/compose/docker-compose.yml run --rm --no-deps scheduler'" >> ~/.bashrc
```

```bash
source ~/.bashrc
```

9. Check the queue:

```bash
ytc health
```

## 6. Keywords and channels

1. Load the built-in Iraq place names:

```bash
ytc keywords import-seed
```

2. Add your own keywords, with their other spellings (Arabic, Kurdish or English). `-ambiguous` means a second keyword must also
   match. They're stored only in the database, never in the repository:

```bash
ytc keywords add -kind brand -variants "مثال|example" "Example brand"
```

   yts also makes keywords itself, from words Iraqi channels use. How, and what to do after keywords changed: §40.

3. Put the channel list in a file, one `@handle`, channel URL or `UC…` ID per line:

```bash
nano /etc/securebrand-youtube/channels.txt
```

4. Import it. Core channels are collected in full; `-kind mention` is for channels that only sometimes mention Iraq:

```bash
ytc channels import /etc/securebrand-youtube/channels.txt
```

5. See the channels and their status:

```bash
ytc channels list
```

To move the Phase 0 channel list over, copy `/etc/securebrand-youtube/phase0-channels.txt` from the droplet and import it the same
way.

## 7. Watching it

Prometheus and Alertmanager listen on the server's 127.0.0.1 only. Reach them through an SSH tunnel.

1. On your own computer, open the tunnel and keep the window open:

```bash
ssh -N -L 9090:127.0.0.1:9090 -L 9093:127.0.0.1:9093 root@SERVER_IP
```

2. Open http://localhost:9090/alerts for the alert list and http://localhost:9093 for Alertmanager.

What to look at (plan §8.13):

- `yt_pool_speed` below 1: the pool brake is on (many IPs blocked on page requests; the player's and images' refusals don't
  count).
- `yt_images_stopped` at 1: images rest for an hour after several refusals ("The pace of images", below). Everything else goes on.
- `yt_freshness_debt_hours`: work running late, per tier. If it grows, add proxy IPs (`yt_capacity_recommended_ips`).
- `yt_capacity_stretch`: how many times less often tiers C, D and M are refreshed (1 = as planned). See below.
- `yt_capacity_report_timestamp_seconds`: when the newest capacity plan was made; the `yt_capacity_*` values are from it.
  The alert CapacityPlanStale fires when it is over 2 hours old.
- `yt_fill_rate` against `yt_fill_rate_baseline`: a big drop means YouTube changed a page.
  `endpoint="watch", field="date"` is the share of videos whose date line under the title could be read. It stands in for the
  player's date: near 0, the backfill can't tell where a channel's Shorts leave the window while the player is blocked.
- `yt_erasure_oldest_pending_seconds` and `yt_suppression_violations`: must stay low and 0.

**Refreshing less often when the collector is full.** Every hour the scheduler's capacity planner compares what the collector can
do with what the schedule asks for. What it can do is the smaller of two limits:

- **What the IPs can do:** each IP makes a request every gap plus about 0.7 s for the answer: about 1,333 an hour at 2 s. That is
  counted at 70% busy, which leaves 30% for retries, rests and the lowest-priority work (backfill, commenter enrichment, images).
  `scheduler.targetUse` sets that share ("How much of the IPs the plan may fill", below).
- **What the jobs at once can do** (`worker.workers`, without those kept for pictures): a job reads one page after another, so more
  IPs alone make no more requests. The plan takes the requests that a busy hour of each kind of job made in the last day, for what
  the schedule asks for (together the log's `per_job_hour`), and counts 90% of the jobs' time. With less than 10 busy job-hours
  in the last day, or a worker of an older release, it counts the IPs alone. `yt_capacity_limit_per_hour{by="ips"}` and
  `{by="jobs"}` show both limits, `yt_capacity_recommended_jobs` the jobs at once that would make a stretch unnecessary. That
  number is advice only: more than 30 is the owner's word.
- **What the schedule asks for,** from what each kind of job really cost in the last day. A job that comes back within the day
  counts as often as it runs, by its own last interval (since 22 December; before, each counted once a day, so the plan and
  its IP advice were too low). A job that hasn't run yet counts once, so on a new database the first hours' plans are low. It
  comes in two parts:
  - work that is never slowed: new uploads, the feeds and tab checks of every channel, tiers A and B, backfill and discovery;
  - refreshes that can be: tiers C, D and M's channel snapshots, posts, playlists, video stats and comment scans.

  With `worker.commentPageNumbers: on`, a comment check's page stands for the video's own reading, so many of a video's
  refreshes never run. Since the release after 28 December the plan leaves those out (the log's `pages_per_hour`,
  `yt_capacity_pages_per_hour`). Before, it counted 46,315 requests an hour on 28 December where about 36,500 were needed.

  Images and commenter enrichment, the lowest priority, are left out: they run in whatever time is left and never slow a
  refresh (the log's `spare_time_per_hour`). Their backlog is not freshness debt either: the log shows it as
  `spare_debt_hours`, apart from the tiers. Debt under "-" is work of no listed channel: discovery's searches and candidate
  checks, and videos of channels not on the list.

A worker that shuts down marks itself stopped, so the pod that replaces it isn't counted twice.

**When the scheduler keeps restarting.** Look at why it was stopped. `OOMKilled` means out of memory: the last
`scheduler task starts` line in its log before the stop names the task (since the release of 1 January). Pause that task by its
name until it is fixed; everything else goes on:

```yaml
scheduler:
  pauseTasks: ["keyword suggestions"]
```

On 1 January it was this task: it held the words of a week's videos in memory, several hundred thousand while new channels are
loaded. Now it keeps counts only, so the pause can end with that release.

**The scheduler's tasks after a restart.** The scheduler runs its tasks one after another. Each task that runs an hour or more
apart (the capacity plan, the archive, the privacy audit, the commenter graph, the tiers and the rest) keeps its last run in
the settings table (`scheduler/last/<task>`). A restart, such as a deploy, therefore doesn't re-run the daily and weekly tasks,
and the hourly ones, such as the capacity plan, don't wait behind them: they run when they are due. When several are due at
once, the one with the shortest period goes first. The metrics, every minute, run at start as before. A task the restart cut
short is run again by the next scheduler. Before 14 November every restart re-ran them all, the hourly plan last, so two
deploys an hour apart could leave the plan hours old.

**Pausing the scheduler in an incident** (14 November, for a database under strain). Two chart values; neither deletes anything,
and collection goes on:

```yaml
scheduler:
  pauseTasks: ["commenter graph", "privacy audit", "enrichment order", "tiers"]
```

skips those tasks until they are removed from the list; then they run as usual (a paused task's last run is not changed). The
heaviest on the database are the commenter graph (rewrites the whole commenter-to-channel table in one transaction) and the
privacy audit (reads every ID of every table). The names are those in the scheduler's log ("scheduler task failed" lines); an
unknown name stops the scheduler from starting, and its log lists the right ones.

```yaml
scheduler:
  replicas: 0
```

pauses the whole scheduler. The worker keeps collecting. What waits: the `yt_*` database metrics (MonitorStale fires), the
capacity plan, outbox pruning, outgoing webhooks (they queue) and the hourly re-arm of jobs. Set it back to 1 to resume; never
more than 1.

**The order of the queue** (the owner, D-052, 11 November). Workers take due jobs by priority. Within a priority, tier A's jobs
go first, then tier B's, then the rest (tiers C, D and M, and jobs of no listed channel). Within a tier, the oldest due job
goes first.

- **P0:** new uploads' first reading, and the feed and tab checks that find them. A live stream stays at P0 while it is live or
  about to start.
- **P1:** comment scans of videos and posts under two days old, and a new video's first thumbnail (D-061).
- **P2:** refreshes: later readings of a video, comment scans once it is two days old, channel snapshots, posts, sweeps and
  searches; and a listed channel's new or changed avatar or banner (D-061).
- **P3:** backfill, the first comment scan and the first thumbnail of a backfilled video or post, a thumbnail's recheck a
  week on, playlists and candidate checks.
- **P4:** commenter profiles and the other images (older ones queued before D-061, post images, commenters' avatars), in
  spare time only. Commenters' avatars also have a share of the jobs (below).

**What runs now, and what waits?** (read-only, no channel names; 23 ms on 400,000 jobs). Run it three times, a minute apart:

```sql
SET statement_timeout = '60s';
WITH q AS (
  SELECT lease_until IS NOT NULL AND lease_until >= now() AS running, priority, tier_rank, kind, channel_id, count(*) AS n, min(due_at) AS oldest
  FROM schedule WHERE dead_at IS NULL AND (due_at <= now() OR lease_until >= now()) GROUP BY 1, 2, 3, 4, 5)
SELECT CASE WHEN running THEN 'a running now' ELSE 'b waiting' END AS state, priority, tier_rank, kind, sum(n) AS jobs,
       count(channel_id) AS channels, max(n) AS most_in_one_channel,
       to_char(min(oldest) AT TIME ZONE 'Asia/Baghdad', 'DD Mon HH24:MI') AS oldest_due
FROM q GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4;
```

- Work at P3 stands still while older work of the same tier, or of a tier before it, waits. On 27 December none of tier B's 43,010
  older videos ran for hours, because tier B's older comments came first; by the next morning all were read.
- Little falls although jobs are free: look at `most_in_one_channel`. One channel gets `worker.channelJobs` jobs at most, and its new
  videos and refreshes take them first.
- P3 has no running job in all three runs, and P0 to P2 wait: there is no room left. More jobs help only while the requests are well
  below what the exits can do (about 53,300 an hour with 40).

**Jobs at once for one channel** (the owner, 25 December: "yes to up to 3 jobs at once for one channel"). `worker.channelJobs`
(3 in production, 1 by default) is the most jobs that run at the same time for one channel, whatever their kind. They are part
of `worker.workers`, on the same exits with the same pacing, so the total of requests doesn't change. Two jobs never work on
the same item: a video's details and its comments, or two checks of the channel itself, still take turns. One job at a time was
not enough for channels with more than about 50 to 70 uploads a day.
- To change it, set the value and deploy (the worker restarts). 1 gives the old rule back.
- `ytcollect health` shows how much of a tier's overdue work its 10 busiest channels hold.

**The share for commenters' pictures** (the owner, 25 December: "Yes, use 3 of the 20 workers for commenters' pictures").
`worker.avatarWorkers` (1 in production since the pace below: one job downloads about 120 a minute; 0 by default) is how many
of the `worker.workers` jobs download commenters' profile pictures while any are waiting, whatever else is due. The total stays `worker.workers`, on the same exits with the same pacing.
- With no picture waiting, those jobs take the queue's next work like the others. When pictures come again, each job of the
  share returns to them as soon as a job ends: a running job is never interrupted.
- To change it, set the value and deploy (the worker restarts). It must be below `worker.workers`. 0 gives the plain order above.
- `ytcollect switch media off` and `worker.mediaHold: [author_avatar]` stop the share too.
- Progress: `yt_commenter_avatars{state="waiting"}` falls and `yt_commenter_avatars_24h` rises.

**The pace of images** (the owner, 25 December: "refused pictures are set aside, they never slow down videos and comments, and
pictures come at 60 a minute"). That day five commenters' pictures, refused by every IP that asked, were each tried again
within minutes on three more IPs. The refusals fed the pool brake, and everything ran at 10–15%. Now, for every kind of image:
- **The pace:** at most `worker.imagesPerMinute` (60) a minute over all IPs together, inside each IP's own gap. 0 lifts it. Raise
  it step by step, after a day without stops, and `worker.avatarWorkers` with it (one job per 100 a minute).
- **A picture that three IPs were refused** is set aside: it is tried again after a day, then after a week, then given up until it
  changes. No IP rests for it. The job's error has the status (`HTTP 403`), and `yt_images_refused_total` counts these.
- **An IP that refused a picture which another IP then got** rests, for images only.
- **Images stop for an hour** after three pictures in a row that every IP was refused, or when more than a fifth of the IPs rest for
  images. Their jobs keep their place, and nobody takes them meanwhile. The log says "image downloads stopped for a while", and
  `yt_images_stops_total` counts the stops. If they keep coming, lower the pace.
- An image's refusal never slows page requests and never counts towards quarantine.

See the pictures set aside, by status:

```sql
SELECT split_part(entity_id, ':', 1) AS image, substring(last_error FROM 'HTTP [0-9]+') AS answer, failures AS tries, count(*)
FROM schedule WHERE kind = 'media' AND last_error LIKE '%refused this picture%' GROUP BY 1, 2, 3 ORDER BY 1, 2, 3;
```

A job's priority follows what it does each time it runs: after its first reading, a video's next run is a P2 refresh. The
queue table in `ytcollect health` shows this as most video jobs at P2 and only new ones at P0. If P0 or P1 holds thousands
of due jobs, the IPs can't keep up even with new work: that is the time to add IPs.

When that is more than the IPs can do, the planner refreshes C, D and M less often (the "stretch", at most 8 times), by up to 1.5
times per hour. New uploads are found as soon as before: the feeds and tab checks are never slowed. The scheduler's log line
"capacity plan" shows both parts, the stretch and the IPs that would make it unnecessary (`recommended_ips`).

To slow refreshes down on purpose, set a floor (1 to 8) in the chart. The planner never goes below it:

```yaml
scheduler:
  minStretch: 2
```

**How much of the IPs the plan may fill.** `scheduler.targetUse` (0.5 to 1; 0.7 by default, 0.9 in production) is the share of
the IPs' limit up to which the planner slows nothing. It changes no request's pace: the gap per IP, the brake and the rests stay
as they are. On 28 December the 40 IPs ran at 95% of their limit for 24 hours with 80 blocks in 1.2 million requests, so 70% would
have slowed tier C for nothing.

- **The IPs it recommends don't depend on it.** `recommended_ips`, `yt_capacity_recommended_ips` and `ytcollect report` always
  count 70% busy. (They do fall with the release that leaves out the refreshes that never run: that is the count, not the setting.)
- **What it risks:** on a day when YouTube slows the IPs, less room is left, and the planner doesn't see it: it counts what the
  IPs can do at their normal speed.
- **The first sign of such a day is `yt_discovery_late_jobs`** (jobs of new uploads, comments and refreshes over 30 minutes
  late): normally 0 to a few. Over 100, following new channels pauses by itself (§35). Tier C is late first, because A and B go
  before it. `yt_pool_speed` below 1 or more than 1 blocked request in 1,000 says it is the IPs; `yt_freshness_debt_hours` for
  C shows how much is late.
- **The way back** is one value, and only the scheduler restarts. The next hourly plan uses it:

```yaml
scheduler:
  targetUse: 0.7
```

When the stretch sits at 8 and `yt_freshness_debt_hours` still grows, the work that is never slowed fills the IPs alone: add IPs, or
find fewer channels.

**Quarantined IPs.** An IP blocked on page requests at least 3 times in a day (UTC), 3 days in a row, is quarantined: no job
uses it. Player blocks never count (the player is blocked often by design), nor do images' refusals. A quarantine outlives a restart. See them, with
each IP's page and player blocks since the worker started:

```bash
ytcollect proxies
```

Release one once its provider has replaced it, or once you are sure the blocks have passed (the worker picks it up within a
minute):

```bash
ytcollect proxies release px-0a1b2c
```

Or every quarantined IP:

```bash
ytcollect proxies release -all
```

**Alert `AllProxiesQuarantined`**: every IP is quarantined, so nothing is collected. The worker takes no jobs meanwhile, so none
fail or are pushed back. The alert comes from the database, so it fires even when the worker isn't Ready. Replace the IPs, or
release them when the blocks have passed.

**Health endpoints.** The worker (`:9101`) and the scheduler (`:9102`) answer on their ops port. The push receiver answers on its own
port (`:8080`).

| Endpoint | Answers |
|---|---|
| `/healthz` | 200 while the process runs, also while it shuts down |
| `/readyz` | 200 when the database answers (and, for the worker, at least one proxy isn't quarantined). Otherwise 503, with the names of the failed checks. 503 `draining` once a shutdown has started |
| `/metrics` | Prometheus (worker and scheduler) |

**Dead jobs.** A job that fails ten times in a row for reasons of its own is marked dead and isn't retried. Examples: a page that
won't parse, or an error YouTube gives for that one item. Image downloads and commenter profiles die after five failures,
discovery checks after six. Blocks, a pool with no free IP, timeouts and a database that can't be reached never count, so an outage
can't kill jobs. The alert `DeadJobs` fires while any are dead.

1. See how many, by kind and reason (no IDs are shown):

```bash
docker compose exec worker ytcollect jobs dead
```

2. Once the cause is fixed (usually a parser update), bring them back. Replace `KIND` with the kind from step 1:

```bash
docker compose exec worker ytcollect jobs requeue -kind KIND
```

**Proxies.** `yt_proxy_bytes_total` counts the traffic each proxy IP carries. `yt_proxies_healthy` against `yt_proxies_total` shows
how many IPs can serve pages now. The alert `ProxiesHealthyLow` fires when fewer than 3 (or under half) are usable for 15 minutes.
Player rests don't count against an IP.

**What it costs.** Every job records what it used: requests, bytes on the wire and blocks, per hour and job kind, and per day and
channel. The scheduler also records the database size every hour. `ytcollect report` turns this into the cost per channel per day,
by tier, and in total. It projects the cost to 1,000 and 10,000 channels, with the proxy IPs needed. It shows counts only, never
names, IDs or text.

1. The last 48 hours, on the screen:

```bash
docker compose exec scheduler ytcollect report
```

2. Whole days, Iraq time, saved as a file in the data folder, where the server sees it at the same path. Change the dates to the
   ones you want:

```bash
docker compose exec scheduler ytcollect report -from 2026-11-10 -to 2026-11-12 -o /var/lib/securebrand-youtube/report.md
```

`-channels 1000,10000,50000` projects to other counts; `-json` gives the same report as JSON. Memory and CPU come from the
metrics (`process_resident_memory_bytes`, `process_cpu_seconds_total`), not from the report. The worker's `-backfill-days`
(default 365) sets how far back a new channel's uploads are read; a pilot can start with `-backfill-days 7`.

**Stopping.** On a stop, the worker takes no new jobs, gives running jobs 20 seconds (`-drain`) to finish, then interrupts the rest
and hands them back. They run again at once on another worker, and the attempt doesn't count. The Compose file gives the worker
30 seconds before Docker kills it. On Kubernetes, keep the pod's termination grace period above `-drain` plus about 10 seconds.

To send alerts to your system, add a receiver in [deploy/alertmanager/alertmanager.yml](../deploy/alertmanager/alertmanager.yml)
(it has an example), then restart Alertmanager:

```bash
docker compose restart alertmanager
```

## 8. Erasure requests

Since the owner's D-098 (20 December) erasure requests come from the client service on the Kafka topic `lifecycle.erasure.v1`
(contracts v1.8.0). The relay reads them with the consumer group `yts-erasure`. `ytcollect erase` is retired. A request names a
YouTube account and a replacement ID (`yt:account:erased:<random>`, the same in every service).

What an erasure does:

- **Deletes what describes the person:** the channel's and the commenter's profile with its history (snapshots, changes, About
  panels), profile pictures and banners (files, rows and acknowledgements), badges, the links and accounts found on their page,
  their discovery candidate and its score, and their profile events still in the outbox.
- **Keeps their content:** videos, posts, playlists, comments, replies, media and their numbers, with the text as written. The
  account's ID in them is replaced by the replacement (the owner of a video, post, playlist or image; the author of a comment; the
  owner of the post a comment is on). A comment's author name, handle, picture and badges are cleared.
- **Publishes the kept records again** with the replacement and a newer version, and sends a tombstone (an empty record) for the
  account on `content.account.v1`, `content.account_snapshot.v1`, `yt.channel.v1`, `yt.channel_snapshot.v1` and
  `yt.author_profile.v1`.
- **Keeps it in force:** the account's keyed hash goes on the suppression list with its replacement. Its profile is never stored
  again, and what it writes later (a comment on a video yts follows) is stored under the replacement. Its own channel is no longer
  checked; its videos and posts already followed are.
- Removes or rewrites the archive files within an hour (the account's profile lines go; its content lines get the replacement).
- **Rewrites the raw files** under `yts/keep/` in the raw bucket (section 4) that name the account, the same way: the profile parts
  go (header, About panel, name, handle, picture, badges, subscriber count), the ID becomes the replacement where it appears (in
  the page tokens that encode it, the ID is emptied), and the videos, posts and comments in the file stay with the text as written.
  A file that holds nothing but the account's profile (its About panel, say) is deleted. New raw files naming the account are
  stored rewritten from the moment the worker's list has the account (within a minute). Files under `yts/30d/` are not rewritten:
  they go within 30 days.
- Tells webhook receivers that take `erasure` events.

**Two passes.** A worker erases a request at once, then again 10 minutes later: by then every replica's suppression list has
reloaded (the worker, the relay and the push receiver reload it every minute), so what a replica stored in between is erased too.
The account's plain ID stays on the request until the second pass is done, then it is cleared. Neither pass relies on the daily
privacy audit, which production may pause (`scheduler.pauseTasks`).

**Raw files.** The scheduler's `raw scrub` task (every 10 minutes, at most 1,000 files a run, `-raw-scrub-budget`) reads each file
under `yts/keep/` once and records, by keyed hash, the accounts it names (tables `raw_files` and `raw_accounts`, no plain IDs). An
erasure finds the files already read through those tables and rewrites them in its first pass; files not read yet are rewritten by
the task when it reads them. The first runs after an upgrade read the files kept so far, 1,000 every 10 minutes. The log line
`raw files scrubbed` gives counts only (read, rewritten, deleted, unreadable).

**After a move to another bucket (the owner's D-199: the raw answers go to Hetzner's storage).** The task reads the files in the
order of their names, which start with the date, and remembers the last one. Older files copied in afterwards lie behind that
point and would never be read, so an erasure would miss them. Before `relay.erasure.mode` goes to `apply`:

1. Copy everything under `yts/keep/` to the new bucket under the same names, and compare the two counts.
2. Let the task start again from the first file (only with the release of 1 January or a later one: before, a run under way at that
   moment undid it). It reads the files it has no record of, 1,000 every 10 minutes:

```sql
UPDATE settings SET value = '{"cursor": ""}', updated_at = now() WHERE key = 'raw_scrub';
```

3. Wait until this shows a time. It is empty until every file has been read:

```sql
SELECT value->>'all_read' AS all_read FROM settings WHERE key = 'raw_scrub';
```

4. The files left in the old bucket are out of an erasure's reach. Until the owner has decided that they may be deleted, and they
   are, erasures stay on `record`.

A rule that deletes old files in the new bucket may cover only `yts/30d/`, never `yts/keep/`.

The relay's mode (chart value `relay.erasure.mode`) decides what a request does:

- `record` (the start): the request is kept and what it would change is counted, nothing is erased;
- `apply`: the account is suppressed at once and a worker erases it within a minute. Requests kept while recording are carried
  out when the relay starts in this mode;
- `off`: the topic is not read; requests wait in Kafka.

The owner switches `record` to `apply` in gitops. Running a request again (a replay of the topic) changes nothing more.

**The answer (22 December, contracts v1.15.0).** In `apply` mode yts answers each request once on
`lifecycle.erasure_outcomes.v1` (key `<request_id>:yts`), so our staff see in the portal when it is finished. The scheduler's
task `erasure answers` looks every 5 minutes, and a request is answered only when all of this is true:

1. both passes are done;
2. every event up to the end of the second pass is in Kafka: the records published again and the tombstone (a record of the
   account that the contract refused holds the answer back until it is fixed);
3. the raw scrub has read every file under `yts/keep/`, in a run that began after the second pass;
4. every archive file has been scrubbed since the request;
5. the webhook event naming the account, if webhooks are on, is delivered (or given up) and its ID removed.

Files under `yts/30d/` are neither waited for nor looked into: the bucket deletes them within 30 days. When nothing is behind, the
answer comes 10 to 75 minutes after the request; the longest wait is for the hourly archive scrub.

| Answer | When |
|---|---|
| `DONE` | Something about the account was found (rows, a raw file or an archive line) and is gone. A replay repeats it |
| `NOTHING_HELD` | Nothing was found (a file under `yts/30d/` may still name the account until it expires). The account is on the suppression list all the same |
| `REFUSED`, `REPLACEMENT_TAKEN` | The request's replacement already stands for another account. Nothing is erased; a corrected request is taken as usual |
| `REFUSED`, `INVALID` | The record can't be used, but says which request it is. One without a usable reference is only counted |

An answer never holds the account's ID or its replacement. If a request's own reference contains one of them, the request is carried
out and not answered (the relay logs that, without the reference). `record` mode answers nothing, so no answer always means "not
yet". Unusable records read in `record` mode are only counted, also after the switch.

The relay sends the answers apart from everything else. **Before `apply`, the topic must exist and yts must be allowed to write to
it.** If not, only the answers wait: the relay logs "answers to erasure requests not sent" and tries again every 10 minutes, and
`OutboxBacklog` fires after about 45 minutes.

**Alert `ErasureRequestOverdue`**: a request has not been finished and answered 48 hours after it came. If `ytc erasures` shows
`pending`, the worker hasn't run it. If it shows `done` with no answer, one of points 2 to 5 is missing: see `ytcollect outbox`
(waiting or refused events), the scheduler's log for `raw scrub` and `archive scrub`, and `yt_archive_unscrubbed_seconds`.

1. List the requests, their state (`recorded`, `pending`, `done`, `failed`: refused or in error) and the answer given. The request
   column shows the order reference `D-098/…`:

```bash
ytc erasures
```

2. See what each step changed (row counts only; in `record` mode the steps start with `would:`):

```bash
docker compose exec postgres psql -U ytcollect -c "SELECT request_id, step, rows FROM erasure_audit ORDER BY id DESC LIMIT 60"
```

The relay's metric `yt_erasure_records_total{result}` counts what it read: `accepted`, `recorded`, `not_youtube`, `person` (a
person's accounts come in records of their own), `tombstone` (ignored: an erasure is never undone), `invalid` and
`replacement_taken`. `yt_erasure_outcomes{outcome}` counts the requests answered, by answer (unusable records are not among them).
`yt_erasure_mode{mode}` shows the mode in force. Nothing logged names an account.

When it runs, the daily privacy audit also erases again anything that comes back (after a restore, for example). Entries made
before D-098 keep their old effect: everything about them is deleted (raw files are not rewritten for them).

**Limits of the raw rewrite.** A part of a raw file is linked to the account by its ID, its handle, or a name or picture found
next to them in the same file. A part that shows only the account's picture or name, with nothing else of it anywhere in the same
file, can't be linked and stays. Playlists derived from the channel (`UU…`) become `UU` plus the replacement.

## 9. Backups

The `backup` service dumps the database every 24 hours (the first one when the stack starts) into
`/var/lib/securebrand-youtube/backups`. It keeps 30 days. The scheduler writes `suppression-list.jsonl` there every hour.

**Copy the folder off the server every day** (plan §7.1 item 8). For example, to a Hetzner Storage Box over SSH:

1. Make an SSH key for the copy, without a passphrase:

```bash
ssh-keygen -t ed25519 -N "" -f /root/.ssh/backup_box
```

2. Install it on the Storage Box. In this command and the next, replace `BOXUSER` with the box's user name (like `u123456`) and
   `BOXHOST` with its host name (like `u123456.your-storagebox.de`). It asks for the box password once:

```bash
ssh-copy-id -p 23 -s -i /root/.ssh/backup_box.pub BOXUSER@BOXHOST
```

3. Add a daily copy at 04:00 Iraq time (01:00 UTC):

```bash
(crontab -l 2>/dev/null; echo '0 1 * * * rsync -a --delete -e "ssh -p 23 -i /root/.ssh/backup_box" /var/lib/securebrand-youtube/backups/ BOXUSER@BOXHOST:ytcollect-backups/') | crontab -
```

Also keep a copy of `/etc/securebrand-youtube` somewhere safe and off the server. It holds the secrets, so keep it encrypted, for
example in a password manager.

**Restoring a backup** (stop collection, restore, put back newer erasures, run the audit):

1. Stop the services that write:

```bash
docker compose stop scheduler worker
```

2. Restore the dump you choose (list them with `ls /var/lib/securebrand-youtube/backups`):

```bash
docker compose exec -T postgres pg_restore -U ytcollect -d ytcollect --clean --if-exists < /var/lib/securebrand-youtube/backups/ytcollect-YYYYMMDDTHHMMZ.dump
```

3. Put back the erasures made after that dump:

```bash
ytc suppression import /var/lib/securebrand-youtube/backups/suppression-list.jsonl
```

4. Erase again what the old dump brought back:

```bash
ytc privacy-audit
```

5. Start the services:

```bash
docker compose start scheduler worker
```

## 10. The archive

Every day the scheduler moves monthly history older than 12 months (snapshots, comment versions, commenter profiles) into
compressed files in storage (D27). Each file is checked before Postgres drops that month. Nothing is deleted.

1. See what is archived:

```bash
ytc archive list
```

2. Find archived rows, for example the comment versions on one channel in 2025. Replace `CHANNEL_ID` with the channel's `UC…` ID:

```bash
ytc archive search -table comment_versions -channel CHANNEL_ID -from 2025-01 -to 2025-12 > /root/found.jsonl
```

3. Put a month back into Postgres for 30 days, for reports that need it in SQL:

```bash
ytc archive restore -table video_snapshots -month 2025-03 -days 30
```

## 11. Webhooks

Webhooks send events to your other systems (D20): `video.relevant`, `post.relevant`, `channel.listed` and `erasure`. Each request is
signed. A failed delivery is retried for about a day and a half, then marked dead. They're off until you add endpoints.

1. Create a shared secret for the receiver. Give it to the receiving side through a secure channel, never a chat:

```bash
(umask 077; openssl rand -hex 32 > /etc/securebrand-youtube/webhook_fbs_secret)
```

2. Create the endpoints file:

```bash
nano /etc/securebrand-youtube/webhooks.json
```

```json
{"endpoints": [{"name": "fbs", "url": "https://hooks.example.com/youtube",
  "secret_file": "/etc/securebrand-youtube/webhook_fbs_secret",
  "events": ["video.relevant", "post.relevant", "channel.listed", "erasure"]}]}
```

3. Restart the scheduler and the worker so they read it:

```bash
docker compose restart scheduler worker
```

4. Send a signed test ping:

```bash
ytc webhooks test -endpoint fbs
```

5. See the deliveries, and queue the dead ones again once the receiver is fixed:

```bash
ytc webhooks list
```

```bash
ytc webhooks retry -endpoint fbs
```

**For the receiving side.** Each request is a JSON `POST` with this body:

```json
{"id": 123, "type": "video.relevant", "created_at": "2026-11-03T12:00:00Z", "data": {"video_id": "...", "channel_id": "...", "title": "...", "url": "..."}}
```

It carries these headers:

- `X-SecureBrand-Event`: the event type.
- `X-SecureBrand-Delivery`: the event ID. It's the same on every retry, so use it to drop duplicates.
- `X-SecureBrand-Timestamp`: Unix seconds.
- `X-SecureBrand-Signature`: `v1=` followed by the hex HMAC-SHA256 of `timestamp + "." + body`, with the shared secret.

Check the signature and that the timestamp is within 5 minutes, then answer with any 2xx status. In Python:

```python
import hashlib, hmac, time

def verify(secret: bytes, headers, body: bytes) -> bool:
    ts = headers["X-SecureBrand-Timestamp"]
    if abs(time.time() - int(ts)) > 300:
        return False
    want = "v1=" + hmac.new(secret, ts.encode() + b"." + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(want, headers["X-SecureBrand-Signature"])
```

An `erasure` event (`{"kind": "author", "id": "UC…"}`) means: delete what you stored about that item. After delivery, the ID is
removed from the sending side.

## 12. Push notifications (later, D23)

When a public subdomain exists (for example `push.example.com`):

1. Point the subdomain at the server and put HTTPS in front of `127.0.0.1:8080`, for example with Caddy.
2. Create the push secret:

```bash
(umask 077; openssl rand -hex 32 > /etc/securebrand-youtube/websub_secret)
```

3. Save the public address where Compose reads it. The worker uses it to subscribe each channel, the receiver to answer:

```bash
echo 'YT_WEBSUB_CALLBACK=https://push.example.com/websub' > ~/securebrand-microservices-youtube/deploy/compose/.env
```

4. Start the receiver and restart the others with the new setting:

```bash
docker compose --profile websub up -d
```

## 13. Updating

1. Get the new code:

```bash
cd ~/securebrand-microservices-youtube && git pull
```

2. Rebuild:

```bash
cd deploy/compose && docker compose build
```

3. Restart with the new image. `migrate` runs first and updates the tables:

```bash
docker compose up -d
```

4. Free the disk space old images use:

```bash
docker image prune -f
```

5. Check which build is running:

```bash
docker compose exec scheduler ytcollect version
```

**Releases** (REQ-010 fix 16). Pushing a tag such as `v0.1.0` builds the image with the release and commit stamped in, scans it
and publishes it as `ghcr.io/<owner>/yts:v0.1.0`; the run's summary gives the digest and the Helm values. The base images are
pinned by digest in the `Dockerfile`; to move to newer ones, change each tag and its digest together, and CI scans the result.

## 14. Turning things off

Any job kind can be switched off at once, without a restart. For example, to pause comment collection:

```bash
ytc switch comments off
```

Turn it back on:

```bash
ytc switch comments on
```

`ytc switch all off` pauses all collection.

## 15. Moving the Phase 0 data

Phase 0 data is kept (D26). Before the Phase 0 droplet is shut down, copy its folder to the production server. Run this on the
production server; it asks for the droplet's root password or uses your SSH key:

```bash
rsync -a root@DROPLET_IP:/var/lib/securebrand-youtube/phase0/ /var/lib/securebrand-youtube/phase0/
```

The files stay as they are (JSON lines, readable with any tool), next to the production data.

## 16. The outbox and the relay

Every change yts stores also goes into an outbox table, in the same save (REQ-010 fix 12). The relay (`ytcollect relay`, its own
service on the cluster) sends the outbox to the platform's Kafka: each event as the contract's message (`content.*`, checked first)
and as yts's own (`yt.*`), in one Kafka transaction per batch. Sent events are deleted after a while; unsent ones stay until sent.
While the relay is off or Kafka is down, events wait in the outbox and go when it is back.

Sent events stay in the outbox for `scheduler.outboxKeep` (`6h`, the owner's choice of 1 January, D-209; 7 days before), then
the scheduler's hourly "outbox prune" deletes them; unsent events are never deleted, however long the relay is off. Kafka keeps
the events (`yt.*` for 3 days), and the copy here only serves a replay: of the last 6 hours then, no longer. The value is the
owner's to choose.

**Its size:** an event takes about 1.2 KB with its indexes (measured with synthetic rows: a comment 1.6 KB, its counts 0.8, a
commenter 1.0, a video 2.6, a video's counts 0.8), and the table settles at about one and a half times the events it keeps. At
about 7.5 million events a day (1 January) that is 3 to 4 GB with 6 hours, by calculation. (The 4.1 KB named here before was per
request to YouTube, not per event.)

**A much shorter keep goes in steps** (half of the last value each time, with two prunes in between), so that no single prune
deletes days of events. The table then holds the free room and uses it again, but the disk gets it back only from
`VACUUM (FULL, VERBOSE) event_outbox;`. The worker, the scheduler and the relay can stay up: what they write waits meanwhile, and a
job's lease is 15 minutes. So: once the last step is reached, on a direct connection (not PgBouncer), with
`SET lock_timeout = '5s'; SET statement_timeout = '5min';`, not during the nightly dump, and after a plain
`VACUUM (VERBOSE) event_outbox;`.

**Why comments' counts go out** (since January 2027): `yt_outbox_comment_counts_total`, by `why`. `first` is a new comment's first
likes and replies, which its `content.comment` carries too; `changed` a change; `repeated` the daily repeat of unchanged ones,
which the contract asks for; `left_out` first ones that were not sent again (below).

**To leave the first ones out** (`worker.leaveOutFirstCommentCounts`, off; agreed with the platform on 1 January): a new comment then
goes out once, with its likes and replies in `content.comment`, and not a second time as `content.metrics`. Only when its
`content.comment` of the same save carries both; for a reply its likes, as YouTube gives a reply no number of replies. A comment without
one of them, or already sent before, goes out as always. So do every change, the daily repeat, and all counts of videos, posts and
channels. Readers of the counts must take a comment's first ones from `content.comment`: analysis and the ClickHouse table `comments`
do; the ClickHouse view `metrics_latest` has no row for a comment until its counts change or repeat. Setting it back to false
sends first ones again from then on; those left out before come with their next change or daily repeat.

```
sum by (why) (increase(yt_outbox_comment_counts_total[24h]))
```

What is waiting, by kind:

```bash
ytcollect outbox
```

**A video's comment coverage** (kind `comment_coverage`) goes out after each reading of its comments, as a partial
`content.post.v1` with the coverage alone: the state, how many comments are held, how many YouTube shows, and `synced_at`, when
the reading ended. At once when the state or a count changed; when only the time moved, at most once an hour per video. The
last reading of each video is in the table `comment_reads`. What `synced_at` says and doesn't:
- It is when the comments were last read, not when all of them were. A usual reading takes the newest comments and stops at the
  ones it knows; every comment is read again in the full re-reads (at 7 and 30 days, or at 30 days for tiers C and D).
- A check that stops because YouTube's comment count hasn't changed reads no comments, so `synced_at` stays: for about a day at
  most in the tiers of `worker.lightCommentChecks`, a week for videos over 7 days old (§34), and up to 4 hours with
  `worker.commentCountSkip` (§31).
- It is empty for a video whose comments were never read.

Videos read before this was sent (before 23 December) are sent once by the scheduler's `comment coverage catch-up`, at most 500
every 5 minutes; it then stops for good. For them `synced_at` is when the last of their comments was seen, and empty if they had
none.

Check the waiting events against the contract, without sending anything. It lists any the contract would refuse, with the reason:

```bash
ytcollect outbox check
```

**Alert `OutboxBacklog`** (events have waited more than 30 minutes, once a relay has run): the relay is behind, failing or
stopped. Its log says why ("sending a batch failed"); `yt_relay_transactions_total` shows aborted or failed transactions. Kafka down
or a topic missing (the platform creates them; the relay never does) keeps events waiting; they go when it is fixed.

One relay sends at a time: it holds a lease (a row in the `leases` table, renewed every 5 seconds). A second relay stands by and
tries every 15 seconds; it takes over within about 15 seconds of the first one stopping or losing the lease. While nothing waits,
the relay looks for new events less often, from every second up to every 30 seconds.

**Alert `OutboxRefused`**: some events will not be sent until something changes: the contract refused them (a bug in yts's mapping,
or data the contract can't express), or Kafka can't take them (too large). `ytcollect outbox check` shows each with its reason.
After the fix is deployed, the relay's restart tries them again.

**Without Kafka transactions.** The relay uses the transactional ID `yts-relay`. If Kafka's access rules can't grant it (the
relay's log then says "beginning a transaction" or "committing" failed, with an authorization error such as
`TRANSACTIONAL_ID_AUTHORIZATION_FAILED`), set `relay.transactions: false` in the chart (the flag `-transactions=false`). The relay
then sends each batch without a transaction; the producer stays idempotent, so a retry inside Kafka doesn't write a message twice.
What changes: when part of a batch fails, the events up to the first failure are marked sent and the rest go again, so a consumer
may see a message twice (with the same event ID, which it drops) but never an older message after a newer one for the same post.
`yt_relay_transactions_total` stays at zero in this mode; `yt_relay_published_total` and the `OutboxBacklog` alert work as before.
The start-up log line "relay starting" says `transactions=false`.

## 17. The media hand-off

yts downloads video thumbnails, channel avatars and banners, community post images (`post_image`, fix 21) and commenters'
profile pictures (`author_avatar`, D-097). The contract's rule for media files (R5) is that a file is kept until analysis is
done with it, and at least 24 hours. The relay does this, once storage and Kafka are both there, for the kinds in
`relay.media.kinds`: thumbnails, channel avatars and banners (the owner, 11 November), post images (13 November, "all platforms
media") and commenters' profile pictures (20 December, D-097) by default; kinds not listed are kept.

**Commenters' profile pictures (the owner, D-097).** Every commenter's and reply author's picture is downloaded once, and again
only when it changes, and goes out on `content.media.v1` with role `PROFILE_PICTURE`, owned by the commenter's channel
(`yt:account:<channel>`), as monitored channels' pictures do (D-061).
- When: each comment read queues its commenters' pictures at P4; so does a commenter's enrichment. `worker.avatarWorkers` jobs
  download them beside the other work (§7); without that share they wait for spare time. A picture
  is queued only when its path differs from the last one yts looked at (table `author_avatar_checks`). The path is compared
  without the image host and the size options, so the same picture at another size, or from the channel page's host, is not
  a change. A picture the image host says doesn't exist is remembered too, and not asked for again until the path changes.
- Size: 176 px, the smallest YouTube offers (48, 88, 176, 900) that is at least 100 px; faces need no more.
- Exits and pacing: the same client and proxy pool as comments, one request per new picture, at most `worker.imagesPerMinute`
  a minute over all IPs (§7). A picture that YouTube refuses to every IP is set aside and in the end counted as `missing`.
- Metrics: `yt_commenter_avatars{state}` (`stored`: commenters with a picture; `missing`: the image host had none;
  `waiting`: queued) and `yt_commenter_avatars_24h` (new pictures in the last 24 hours). Counts only.
- Erasure deletes a commenter's pictures and their check row with the rest.

A post's images are one job: the Posts tab gives their addresses (the largest size of each), and the job downloads each one not
stored yet. A post that shows new images is queued again; a page that shows none keeps the stored addresses.

1. Every minute it announces new images of those kinds on `content.media.ready.v1`, each with a deadline 72 hours later
   (`relay.media.keep` in the chart).
2. It reads analysis's acknowledgements from `content.media.processed.v1`, in consumer group `yts-media`. After a retryable
   failure it announces the file again, at most 3 more times.
3. Every 10 minutes it deletes each file that analysis has acknowledged (processed, skipped, or failed for good), and each file
   whose deadline has passed, and says so on `content.media.deleted.v1`.

**Held kinds.** `worker.mediaHold` lists image kinds that are not downloaded for now. Their jobs stay queued and come back
every 7 days, without a request, until the kind is released.
- Production holds nothing. Commenters' profile pictures (`author_avatar`) are downloaded for every commenter since the
  owner's D-097 (20 December; above). Before it they were held, then (earlier on 20 December) downloaded only for candidate
  or listed channels. Thumbnails were held from 12 to 13 November (D-052, "Not now for thumbnails") and released by the
  owner's D-061 ("youtube thumbnails turned on"). Listed channels' avatars and banners are collected and handed off (D-050).
  An override that still holds `author_avatar` (the old shared server's `worker.mediaHold={thumb,author_avatar}`) stops D-097.
- To release a held kind, remove it from `worker.mediaHold`. Its queued jobs then download at their own priority (§7): a
  new video's first thumbnail at P1 (the video's first reading moves it up, with the channel, so tiers A and B go first), a
  backfilled video's at P3, the recheck a week on at P3, a listed channel's new or changed avatar or banner at P2, and the
  rest in spare time (P4).
- To stop all image downloads at once, without a deploy, run `ytcollect switch media off`; `on` restarts them.

The record of every image (its row, and `content.media.v1`) stays forever; only the file goes. With the hand-off off
(`relay.media.handoff: false`, or without Kafka) nothing is announced and nothing is deleted. A deleted avatar or banner is not
downloaded again: yts knows it by its address and its content, so only a new picture is fetched (and handed off).

What the relay has done, by kind and state (`stored`, `announced`, `deleted_processed`, `deleted_expired`), is the metric
`yt_media_handoff`. Files deleted without analysis (`deleted_expired`) mean analysis did not answer within the deadline.

**Alert `MediaPastDeadline`**: files are still in storage an hour after their deadline. The relay could not delete them (its log
says "deleting an analysed file failed", with the storage's answer), or the relay is stopped. When storage answers again, the
next round deletes them.

## 18. The database through PgBouncer

On the platform, PostgreSQL is reached only through PgBouncer in transaction mode, with 50 connections shared by every service
(REQ-023, REQ-024). yts is built for that:

- **Connections:** each process opens at most 4 (the worker 4 to 8, `worker.dbConnections`, below). It sends no startup parameters
  and prepares no statements on the server, and no setting outlives a transaction. One-at-a-time work uses a lease row (the relay)
  or a lock that ends with its transaction (the migrations, new partitions), never a session lock.
- **When the database is full** (no free connection: PostgreSQL's "too many connections", or PgBouncer's `query_wait_timeout`,
  "server login has been failing" or "no more connections allowed"), yts waits and tries again, logging each wait ("the database
  has no free connection; waiting"): the migrations for up to 45 minutes (`migrate.waitForSlot` in the chart; give `helm upgrade` a
  `--timeout` of 60 minutes), the services for up to 10 minutes at start-up, a command run by hand for a minute. A wrong password,
  or any other error, fails at once.
- **While idle:** `/readyz` checks the database at most once a minute and answers from the last result in between; `/healthz`
  doesn't touch it. The worker, the relay and the webhooks look for work less often while they find none, from every second up
  to every 30 seconds, and at once again when work turns up. An idle process touches PostgreSQL about once every few seconds at
  most, so PgBouncer can give its server connection back.

**Does the worker need more than 4?** Its metrics say whether jobs wait for one of its own connections. Look at a full hour:

- how many jobs wait, on average: `rate(yt_db_wait_seconds_total[1h])` (0.5 means that half a job always waits; of 30 jobs, that
  is under 2%);
- how often none was free: `rate(yt_db_waits_total[1h]) / rate(yt_db_uses_total[1h])`;
- now: `yt_db_connections{state="in_use"}` of `yt_db_connections_max`.

Raise it only when more than 1 job waits on average over an hour, one step at a time (5, then 6, up to 8), and only when PgBouncer
has room among its 50: each step is one more for all services together. The worker restarts.

```yaml
worker:
  dbConnections: 5
```

If the database is full for longer than the wait, the migrate Job fails and the deploy stops; run it again once there is room.

## 19. Facebook discovery

The owner, 13 November (D-065): "activate Facebook discovery". When a listed channel's About panel or description has a
Facebook link (facebook.com and its subdomains, fb.com, fb.me), yts sends it to the Facebook collector, which checks the page
and may add it to its own schedule. It uses what yts already reads at each channel refresh: no request is made to YouTube for
it. Commenters are never read.

- **Off by default.** The ops action creates the Secret with the collector's key, then sets `scheduler.fbDiscovery.enabled`,
  `.url` (the collector's API address) and `.secret.name` (and `.secret.key` if not `api_key`). The key is read from the
  mounted file and never logged. If the collector runs in the cluster, also set `networkPolicy.egress.fbDiscovery`.
- **Every 10 minutes** the scheduler records the new links (table `fb_candidates`) and sends the unsent ones, oldest first:
  `POST <url>/v1/discovery/candidates` with `ref` (the link as found), `source` `yts` and `evidence_url` (the channel's page).
- **Each link once**, by the link as found. A channel's new links are sent when its page shows them.
- **At most `dailyLimit` a day** (UTC; 200 to start).
- **503 or 429** (the collector's mentions are off, or it is busy), **401 or 403** (the key): yts waits an hour and tries
  again; the links stay unsent. Another 4xx is recorded as `rejected` and not sent again.
- **What it did:** `yt_fb_candidates{result}`, the links by the collector's answer (`queued`, `on_list`, `added`,
  `public_waiting`, `checked_recently`, `ignored`, or `rejected`), and `unsent`. The scheduler logs "facebook links" with the
  new and sent counts, and "facebook discovery paused" when it waits.
- **Erasure:** erasing a channel deletes its rows here.

## 20. Suggested videos in discovery

The owner, 14 November: "for youtube, we need to add the suggested videos to the discovery as well, as it can lead to new
channels that we didnt discover in other ways".

- **Where they come from:** the side list of the watch page yts already reads at each video's first full reading (core channels'
  videos, and mention channels' Iraq-relevant ones). No extra request.
- **Which count:** a suggestion whose title matches the Iraq keywords, from a channel yts does not know yet. It becomes a
  candidate with the source `suggested` and gets the usual candidate check (3 requests, P3), which lists it, or not, by the
  same rules as search finds (§21). A suggestion of a candidate already waiting counts it again.
- **The limit:** at most `worker.suggestedDaily` new candidates a day (UTC; 500, `-suggested-daily`; 0 turns it off).
- **What to watch:** `yt_discovery_suggested_24h` (new candidates from suggestions in the last day) and the fill rate
  `watch.suggestions`, which falls if YouTube's side list stops matching the parser.

## 21. Discovered channels: in full at 10%

The owner, 14 November (D-076, option 2): "a foreign channel is collected in full once at least 10% of its recent videos relate
to Iraq; below that it stays as now: its Iraq-related videos are still collected, but not its whole channel" (the same bar as
Instagram's D-055).

- **The check that admits a candidate is unchanged** (the country on its About panel is Iraq, its own page matches the
  keywords, or any of its recent or found items match). Candidates still under check are not collected.
- **An admitted channel is a core channel** when its country is Iraq, its own page matches, or **at least 10%** of its recent
  uploads (the first page of its Videos tab) match; before D-076 that share was 30%. A core channel is tiered by its channel score
  (§28) and gets the same jobs as a listed one: channel page, feed and tab checks, posts, playlists, every video with its comments, and the full backfill.
- **Below 10% it is a mention channel** (tier M), as before: its Iraq-related uploads are collected in full, the rest only
  noted; no tab checks, no backfill.
- **A mention channel moves to core once it reaches 10%.** Each feed check counts how many of the feed's latest uploads (about
  15) relate to Iraq (title or description match the keywords, the same test that decides whether its upload is collected).
  At 10% or more, a mention channel discovery admitted becomes core, with its tier, tab checks and backfill (P3); the worker's
  log says "discovered mention channel made core (D-076)". The feed is read anyway (daily for tier M), so this costs no
  request. Feeds are checked again when they change, and once after each worker restart. Mention channels the owner listed
  (`ytcollect channels import -kind mention`), and any whose kind or tier was set by hand (`ytcollect channels set`), never
  move.
- **The share over a month, and the way back** (`discovery.shareCheck`; `"off"` by default). 15 uploads are a small sample, drawn
  anew at every feed check: of a busy channel with 3 videos in 100 about Iraq, two fall into the same 15 within a month in 9 of 10
  cases, and nothing brought it back. With this value yts measures, once a day (scheduler task "foreign channels"), the uploads of the last 28
  days of every channel discovery added, 30 uploads at least:
  - `"count"`: measured, kept (table `channel_shares`) and logged ("channels from abroad, by a month of uploads", numbers only).
    Nothing moves by it. The weeks under 10% count from here, so `"on"` can act at once. The fields `owners_…` count the channels
    of the owner's lists and those set by hand, apart from the found ones: in full, under 10%, and over it only through yts's own words.
  - `"on"`: an "only what matches" channel moves up at 10% of its month; the feed's 15 still decide when it has under 30 uploads. A
    channel collected in full goes back to "only what matches" once it stayed under 10% for 7 days, at most 20 a day, the lowest
    share first. It can move up again after 28 days.
  - **Never back:** the owner's lists, channels added or set by hand, clients' channels, and ones whose own page names Iraq, an Iraqi
    town, an Iraqi phone number or writes Kurdish. The owner's lists that were imported with `-added-by discovery` still move up.
  - **What going back means:** everything stored stays. The tab checks, the backfill and the checks of videos and posts that don't
    match end; a stream that is live or about to start is followed to its end. When it moves up again its past uploads are read again.
  - **When more than half would go back** (and more than 20), none does and the task fails with that reason: then the keywords
    are wrong, not the channels.
  - Switch it on only after the keywords are right (§40) and with the owner's word: it changes which channels are collected in
    full. To undo it, set `"off"`; `ytcollect channels set -kind core` brings a channel back by hand, for good.

```sql
SELECT c.kind, count(*) AS channels, count(*) FILTER (WHERE s.matching * 10 < s.uploads) AS under_10,
       count(*) FILTER (WHERE s.low_since <= now() - interval '7 days') AS due_back,
       count(*) FILTER (WHERE s.matching * 10 >= s.uploads AND s.other_words * 10 < s.uploads) AS over_10_by_own_words_only,
       count(s.up_at) AS moved_up, count(s.back_at) AS moved_back
FROM channel_shares s JOIN channels c ON c.id = s.channel_id GROUP BY 1 ORDER BY 1;
```

- **Importing a list discovery found before** (the owner, 23 December; for a new, empty database): add `-added-by discovery`,
  so these mention channels can move up at 10% as before. Without it every imported channel counts as listed by hand:

```bash
ytcollect channels import -kind mention -tier M -added-by discovery -reason "found before" mention.txt
```

  - **Put the flag on the first import.** A channel already on the list keeps who added it, so a second import with the flag
    doesn't change it.
  - Keep the mention channels the owner chose by hand in a file of their own, and import it without the flag.
  - **A channel already listed in full stays as it is** when it is added or imported as a mention channel: its tier, reason
    and jobs don't change. Only `channels set` moves it down. One that was unlisted takes the new kind.
  - `yt_discovery_listed_24h` counts these channels for their first day.
- **What it costs:** each moved channel is collected in full with its history, and a large one is tier A or B, which the
  stretch never slows. Watch `yt_capacity_*` and `yt_freshness_debt_hours` after the change; `ytcollect health` lists
  channels by tier.

## 22. Accounts on other platforms go to their collectors

The owner, 20 December: "Lets make the discovery more complete by doing all your suggestions".

- **What is read:** nothing new. When yts stores a channel's page (its About links and description) or a commenter's profile,
  it looks for accounts on the platform's other collectors' platforms: Facebook pages and profiles, Instagram and TikTok
  accounts, as addresses or as "Instagram: @name" / "TikTok @name" (and their Arabic spellings).
- **What goes out:** each account once, as `discovery.candidate.v1` with `target_platform` fb, ig or tt, `source_platform` yt,
  source `PROFILE_LINK`, and the YouTube channel it was on as evidence. The table `platform_links` keeps what was sent.
  Accounts on X, Telegram and other platforms without a collector are not sent: the contract refuses those targets in
  production.
- **Erasure:** erasing a channel or a commenter deletes the accounts found on it and their unsent events.
- **Facebook links to fbs (§19)** go on as before, beside this.

## 23. Candidates from the other collectors

The owner, 20 December: discovery made more complete, and "All types of discovery should always be on".

- **What comes in:** `discovery.candidate.v1` events that fbs, igs or tks publish for YouTube (`target_platform` yt), such as a
  channel linked from an Instagram bio. yts's relay reads them (consumer group `yts-discovery`, `relay.discovery`), while it
  holds its lease. yts's own candidates and other platforms' are skipped.
- **What happens:** a channel ID becomes a candidate (source `handoff`, who found it kept) and gets the usual candidate check
  (P3). A handle or youtube.com address is first resolved (job `handin`, P3, one request), then the same. Listed and erased
  channels are left alone. The outcome event names the collector that found it, its platform and how. There is no daily
  limit (D-008).
- **What it needs:** read access to `discovery.candidate.v1` for the group `yts-discovery` on the platform's Kafka. Without
  it the relay logs "reading candidates from the other collectors failed" every 30 seconds and goes on sending as usual.
- **To turn it off:** `relay.discovery.handIn: false`. It also stays off, with a warning in the relay's log, when the relay
  can't read the privacy key: the suppression check needs it, and sending events never waits on it.
- **Erasure:** erasing a channel deletes the handed-in inputs that resolved to it; the audit checks them.

## 24. Linked and mentioned YouTube channels

The owner, 20 December: discovery made more complete, all of it on.

- **Links:** YouTube channels that a channel's About links and description point to (`youtube.com/channel/…`, `/@…`,
  `/c/…`, `/user/…`), and those in a commenter's profile, become candidates (source `link`, the contract's PROFILE_LINK).
- **Mentions:** channels a video's title or description mentions, by address or as a bare "@handle" (YouTube links those),
  become candidates (source `mention`, the contract's MENTION). A bare handle right after another platform's name
  ("Instagram @name") is not taken as YouTube's. A video's text is read for this when it is new or changed, not at every
  refresh.
- **How:** a channel ID goes straight to the candidate check (P3); a handle or address is resolved first (job `handin`,
  one request, P3), as with the other collectors' hand-ins (§23). The channel itself, listed channels and erased ones are
  left out. There is no daily limit (D-008).
- **Frequent commenters:** every commenter's profile is read in spare time (enrichment), the most active on Iraq-relevant
  content first, and a commenter with uploads of their own goes to the candidate check, as before.

## 25. Search: hashtag pages and extra spellings

The owner, 20 December: keyword and hashtag search, including expanded variants (Iraqi dialect spellings, Arabizi,
nicknames, Kurdish, hashtags).

- **Every spelling is searched.** Each spelling of an active, searched keyword is its own search term (website search, and
  the official API for priority keywords when its key is there: the Secret `yts`, key `youtube_api_key`).
- **Hashtag pages:** for a one-word term, yts also reads its hashtag page (`youtube.com/hashtag/<word>`, up to 3 pages,
  stopping at what it found before). Its hits are stored with engine `hashtag`; new channels become candidates (source
  `hashtag_search`, the contract's HASHTAG_PAGE). A failed hashtag page doesn't hold up the search.
- **Dates of the videos found:** a list says "5 hours ago", "3 weeks ago" or "1 year ago". A listed channel's video goes out at
  once with that date, as precise as the text (hour, day, week, month or year) and with the text in `displayed`; so do the videos
  given as evidence in `discovery.candidate.v1`, without the text. The video's first reading, usually minutes later, brings the
  exact date from the player or, when that gives none, the date on the page, to the day. Until 26 December every such date was
  called precise to the day. A date is only ever replaced by a more precise one. Migration `0042` gives the videos stored before that day the
  precision their text had and brings their next reading forward: from an hour after it ran, spread over 12 hours.
- **Extra spellings from a plain list,** one per line, `label<TAB>spelling` or `label<TAB>spelling<TAB>kind` (`|` also
  separates; lines starting with "# " are comments). A label names an existing keyword (case ignored), or a new searched
  keyword of that kind (`term` by default). Spellings are added, never removed, and stay when the keyword's own spellings are
  changed. Two ways in:

```bash
ytcollect keywords import-variants variants.txt
```

  or a ConfigMap (`scheduler.variants.configMap` and `.key`), which the scheduler imports hourly when its content changes.
  Until analysis produces the expansions, the list is written by hand.

## 26. Trending in Iraq

The owner, 20 December: discovery made more complete, all of it on.

- **What runs:** the job `trending` (entity `IQ`, P2, hourly), kept by the scheduler's "search terms" task.
- **The website's trending page,** read as region IQ (yts's client always asks as Iraq). YouTube retired its trending page in
  2025; where it no longer answers, nothing is read from it and the job goes on. Its hits are stored with engine `trending`
  and their new channels become candidates (source `trending`, the contract's RELATED, evidence "trending_iq").
- **The official API's most-popular chart for IQ,** when its key is there (the Secret `yts`, key `youtube_api_key`):
  4 pages of 50 a run, 1 unit each, within the day's quota ceiling. Stored as API hits, so the API's 30-day rule applies;
  new channels become candidates (source `api_search`).
- Listed channels' uploads seen on the website's page are queued for reading, as with search; those in the API's chart are not
  (§36). There is no daily limit (D-008).

## 27. The Iraq filter

The owner, 20 December: "an Iraq filter: country field, +964 numbers, Iraqi dialect and place names, into
Candidate.relevance. Low-relevance channels are kept but crawled last".

- **When:** at each candidate check, from what it reads anyway (no request): the About panel's country, the channel's
  title, description, keywords and About text, and its recent titles.
- **Signals** (the contract's `matched_rules`): `region-IQ` (the country says Iraq), `phone-964` (+964, 00964, or an Iraqi
  mobile 07[3-9]x xxx xxxx), `dialect-iq` (two or more Iraqi dialect words), `lang-ckb` (Kurdish writing),
  `recent-matching` (10% or more of recent uploads match). The Iraq keywords it matched (place names and the rest) go in
  `matched_keyword_ids`.
- **Score:** country 0.5, phone 0.3, dialect 0.2, Kurdish 0.2, 0.1 per matched keyword (at most 0.3), and half the share of
  recent uploads that match; at most 1. Under 0.3 is low (`relevant` false).
- **Where it goes:** stored on the candidate (`relevance_*`) and sent in `discovery.candidate.v1`'s `relevance`; an admitted
  channel keeps its score (`channels.relevance_score`).
- **Crawled last:** within each priority, the jobs of a discovered channel scoring under 0.3 go after everyone else's,
  whatever its tier (queue rank 3). It is still collected; a better score moves it back.

## 28. The channel score and tiers

The owner, 20 December: "a channel score (reach, relevance, activity) and tiers, so the crawl budget goes to the best
channels and dormant ones move down".

- **The score** is 0 to 1, from three parts:
  - **reach** (weight 0.6): subscribers on a log scale. 1K is 0.43, 100K is 0.71, 1M is 0.86, 10M is 1.
  - **relevance** (weight 0.2): the Iraq filter's score (§27) doubled, at most 1. The country alone counts as fully Iraqi;
    a +964 number alone counts as 0.6. A channel the owner listed, or one listed before the filter, counts as 1.
  - **activity** (weight 0.2): how recent the newest upload is (two weeks 1, a month 0.75, three months 0.5, six months
    0.25), averaged with how often it uploads (12 or more in 90 days is 1). It is 0.5 while no upload is known.
- **The tier** comes from the score: A at 0.80 or more, B at 0.72 or more, C below. A channel with nothing uploaded in
  180 days is D, whatever its score. Examples:
  - a 150K channel uploading weekly, clearly Iraqi: A (it was B by size);
  - a 10K channel uploading daily: B (was C);
  - a 1M channel quiet for four months: B (was A);
  - a 150K channel quiet for two months: C (was B).
- **When:** at admission (discovery's check, and a mention channel made core), and weekly for every listed core channel
  (the "tiers" task). Only a score that changed is written.
- **Channels followed from the ranking stay in tier C at most** (§35), whatever their score.
- **Tiers set by hand stay** (`ytcollect channels set`). Their score is still kept, so you can see what it would give.
  Mention channels stay tier M.
- **Channels clients watch stay in tier A** (§31) until they are released. They are scored too.
- **Where to see it:** `ytcollect channels list` has a SCORE column. The score is not sent in `yt.channel.v1`; the tier is,
  as before.
- **What it costs:** tier A and B channels are refreshed more often (§6). Active, clearly Iraqi channels move up and quiet
  ones move down, so the total should stay close to the tiers by size. Watch `yt_freshness_debt_hours` after the first
  weekly run.

## 29. Every discovery route

The owner, 20 December: "Lets make the discovery more complete by doing all your suggestions" and "All types of discovery
should always be on". The limits stay: logged out only, no fake accounts, no CAPTCHA or bot-check workarounds, the existing
rate limits and proxy budgets.

| Route | Candidate source | On | Needs | Runbook |
|---|---|---|---|---|
| Website search, keywords and their variants | `web_search` | always | nothing | §25 |
| Official API search | `api_search` | with a key | `youtube_api_key` in the `yts` secret | §3, §25 |
| Hashtag pages | `hashtag_search` | always | nothing | §25 |
| Trending in Iraq | `trending` | always; the API part with a key | the key, for the API part | §26 |
| Suggested videos | `suggested` | always; no daily limit in production (500 by default) | nothing | §20 |
| Commenters' channels | `commenter` | always | nothing | §24 |
| Links and mentions on listed channels and videos | `link`, `mention` | always | nothing | §24 |
| Links to other platforms, sent to their collectors (fbs, igs, tts read them from the topic) | (out, in `discovery.candidate.v1`) | always | the relay and Kafka | §22 |
| The other collectors' YouTube finds | `handoff` | with the relay | the relay, and read access to `discovery.candidate.v1` for group `yts-discovery` | §23 |
| Facebook hand-off to fbs's API (not needed: fbs reads the topic) | (out, fbs's API) | `scheduler.fbDiscovery`, off | fbs's address and a key | §19 |
| Push notifications (new uploads of listed channels) | — | `websub` | a public https address, `websub_secret`, the Ingress | §12, below |

Every candidate gets the same check, the Iraq filter (§27) and the channel score (§28). When it is checked, and whether an
accepted channel is followed at once or waits in one ranking, are settings: §35.

**Is each route working?** The scheduler's metrics show it:

- `yt_discovery_new_24h{source}`: new candidates in the last 24 hours, by the route that found them first;
- `yt_discovery_candidates_by_source{source}`: all candidates, by every route that found them;
- `yt_fb_candidates{result}`: the Facebook hand-off.

A route at 0 for days, while collection runs, needs a look. Its jobs are in `yt_queue_failing{kind}` (`search`,
`trending`, `candidate`, `handin`).

**Push notifications on the new server (D-090: k3s with Traefik).** Off for now: polling covers new uploads (the master,
20 December). When it goes on, the callback is `https://portal.securebrand.io/yt/websub`:

- the receiver is service `yts-websub`, port 8080 (`http`). It answers on any path, so the route needs no rewrite;
- `websub_secret` is in the `yts` secret (the bootstrap writes it);
- set `websub.enabled: true` and `websub.callback: https://portal.securebrand.io/yt/websub`. Then either the platform adds
  the route, or `websub.ingress.enabled: true` with `networkPolicy.ingressNamespace: kube-system` adds an Ingress for that
  host and the exact path only (`websub.ingress.tlsSecret`, or the controller's default certificate). The receiver's
  `/healthz` and `/readyz` stay inside the cluster.

**No daily limits** (the owner: no caps in production, D-008, D-092; the master confirmed on 20 December). Production sets
`worker.suggestedDaily: -1` and `scheduler.fbDiscovery.dailyLimit: -1`; the defaults stay 500 and 200. Without a limit:

- suggested videos still count only Iraq-relevant titles from channels yts doesn't know, and make no extra request;
- each candidate's check is paced like any other job;
- the Facebook hand-off sends at most 1,000 links a run, and still pauses when fbs asks it to.


## 30. The shared keyword list

The platform keeps one keyword list for every collector (contracts v1.3.0 to v1.5.0). It is the Secret `keyword-list` in
yts's namespace, key `keywords.tsv`, written from the owner's GitHub secret. It is never kept in a repository.

- **Format.** One term per line: `term<TAB>language`, or `term<TAB>language<TAB>group`. Blank lines and lines starting with
  `#` are skipped. A term without a group gets the group every service derives (`contracts.KeywordGroup`): a slug for a
  Latin term (`Zain Iraq` gives `zain-iraq`), `k-` and a hash for any other. Give Arabic and Kurdish terms a group, so they
  join their Latin spelling (for example, `بغداد`, `Baghdad` and `Bexda` all under `baghdad`).
- **What yts does with it.**
  - Each group becomes one keyword (source `list`, kind `term`), and each line adds its term as a spelling in its language.
  - Every spelling is matched and searched like any other (§25).
  - A match reports the shared ID, `group:language:spelling` (`contracts.KeywordID`), so every service names the keyword
    the same way.
- **Import.** Production mounts the Secret read-only into the scheduler at `/etc/yts-keyword-list/`
  (`scheduler.keywordList.secret` and `.key`). The mount is optional: the scheduler starts before the Secret exists.
  - Every 10 minutes the scheduler checks the file and imports it when its content changed. The workers' matchers pick
    up the change within a minute.
  - Kubernetes updates a mounted Secret on its own, so a new list arrives without a restart.
  - The log shows counts only (`shared keyword list imported`, with spellings, new keywords and skipped lines), never a
    term.
- **Add-only.** A term taken off the list stays in yts. To stop matching it, switch its keyword off:
  - find its ID with `ytcollect keywords list` (source `list`);
  - then run `ytcollect keywords set -active=false <id>`.

  It stays off after later imports. Shared-list keywords can't be removed, only switched off, so an import doesn't bring
  them back by surprise.
- **By hand**, for example to test a list on a copy of the database:

```bash
ytcollect keywords import-list keywords.tsv
```

The plain variants list (§25) still works beside it.

**Analysis's variants** (`analysis.keyword_variants.v1`, the owner's expanded variants). Analysis makes, for each keyword on
the list, its Iraqi dialect spellings, Arabizi, nicknames, misspellings, Kurdish and hashtags. The relay reads them while it
holds the lease (consumer group `yts-analysis`, `relay.analysis`; on by default, with the relay and Kafka).

- Each message replaces one keyword's variants. They join the keyword of its group (the one the list made, or a new one), so
  a match on a variant reports the variant's own shared ID.
- An older version than the one kept changes nothing. A tombstone (the keyword left the list) drops analysis's variants;
  the list's own spellings stay.
- A variant analysis marks ambiguous (also a common word or another name) counts only beside another keyword, and is never
  searched on its own.
- They are kept apart from the other spellings (table `analysis_variants`), so `ytcollect keywords set -variants` doesn't
  touch them. `ytcollect keywords list` shows them with the rest.
- Metrics: `yt_analysis_variant_sets` (keywords with variants) and `yt_analysis_variants{type}` (`plain`, `ambiguous`). The
  relay logs counts per batch (applied, dropped, older, skipped, invalid), never a spelling.

**Analysis's candidate scores** (`analysis.candidate_score.v1`, same consumer group). Analysis scores the candidates yts
sends. Collectors order their checks by the score and drop nothing.

- Ordering: a candidate check still waiting moves within its priority by analysis's band (or, without one, its score):
  - `high` (0.7 or more) goes first, like a tier B channel;
  - `low` (under 0.3) goes last, like the Iraq filter's low channels;
  - the rest, and unscored candidates, keep their turn.
- yts's own check still decides: a low score never rules a channel out.
- A score is kept only for a channel that is a candidate here. Scores live in their own table (`candidate_scores`), so they
  never change the candidate event yts sends. An older score than the one kept changes nothing. A tombstone removes it.
- Erasing a channel removes its score. The daily privacy audit checks the table.
- Metric: `yt_candidate_scores{band}`.

**Analysis's discovered keywords** (`analysis.discovered_keywords.v1`, contracts v1.7.0, same consumer group; the owner's
D-094). Analysis finds extra search terms next to the tracked brands (hashtags, phrases, rising terms, entity names), keeps
those a model accepts, at most 20 per group, and lets a person pin one. yts treats them like variants, at lower trust than
the owner's list:

- Each message replaces one term (keyed by its shared ID; an older version changes nothing). It joins the keyword of its
  group (the list's, or a new one labelled with the group), and a match on it reports the term's own shared ID.
- A spelling a keyword already has (the list's, the seed's, yours, or a variant) stays that keyword's: a discovered term
  never makes an ambiguous keyword count on its own. A term analysis marks ambiguous counts only beside another keyword
  and is never searched.
- Searches: after the list's terms (rank 3 in the queue, not 2), best score first, on the website only and every 6 hours,
  whatever the group's priority. They never use the official API's quota.
- A term stops at its `expires_at` unless pinned, even if no tombstone comes; a tombstone (expired, blocked, or out of the
  group's top 20) stops it at once. The matchers and the search rotation follow within minutes.
- Switching the group's keyword off (`ytcollect keywords set -active=false`) switches its discovered terms off too.
- A term that channels from abroad use as often as Iraqi ones counts only beside another keyword, whatever analysis says, unless
  it is pinned (§40).
- Kept in their own table (`discovered_keywords`); `ytcollect keywords list` shows the active ones with the rest.
- Metric: `yt_discovered_keywords{state}` (`plain`, `ambiguous`, `expired`). The relay logs counts per batch, never a term.

## 31. The channels clients watch

D-088, the pilot plan: clients' accounts are "checked hourly", with alerts "within 60 minutes of posting". The platform's
account registry asks for them on `registry.account_request.v1`. The relay reads it while it holds the lease (consumer group
`yts-requests`). **Off at first**; to switch it on, set the chart value `relay.accountRequests.enabled: true`.

- **Hot** (`ACTION_UPDATE`, `TIER_HOT`): a channel yts already collects goes to tier A and stays there. Its feed is read at
  once, then every 30 minutes. On top of tier A (the owner, 22 December):
  - **the Videos, Shorts and Live tabs every hour**, for what the feed misses: one request per tab, with the full check (and
    the channel page) once a day. While the feed is down and its stand-in reads the tabs, they aren't read twice;
  - **the Posts tab every hour**, one request, at P0 like the other checks for new content;
  - **comments on videos and community posts** every 45 minutes under 2 days old, every 3 hours from day 2 to day 3, both at
    P1; then as in tier A.

  When a channel becomes hot, its young videos' and posts' comment scans move up to these intervals too. The weekly "tiers" task, a list import
  and `ytcollect channels set` don't move it: they set what it goes back to. A mention channel is collected in full
  (its past uploads too) while it is hot.
- **Released** (`ACTION_UPDATE`, `TIER_UNSPECIFIED`): it goes back to its own kind and tier at once, and the weekly task
  decides again. A tier set by hand comes back as it was.
- **A channel yts doesn't collect** is counted and passed over; nothing is added. Other actions and tiers are counted and do
  nothing yet.
- **The cap:** at most `relay.accountRequests.hotMax` (300) at once. Over it, a channel stays in its own tier; the registry
  asks again every day, so it gets in once there is room. Alert: `HotChannelsAtCap`.
- **Unlisting** a hot channel (`ytcollect channels unlist`) ends it. Switching the setting off keeps the channels that are
  already hot; release them in the registry first.
- **Skipping comment scans by YouTube's count** (`worker.commentCountSkip`, off): a scan opens the video's page first, which
  shows the comment count. With this on, a hot channel's scan stops there when an exact count is what it was at the last
  full scan: 1 request instead of about 4. A full scan still comes at least every 4 hours, since one comment deleted and one
  added leave the count the same. **Before switching it on,** check that the count keeps up with the comments:
  `yt_comment_count_checks_total{count,new}` counts tier A's full scans of videos under 3 days old. `count="same",new="yes"`
  is a comment that skipping would have delayed; it should be close to none beside `count="same",new="no"`.
  `yt_comment_scans_skipped_total` counts the scans skipped.
- **What it costs** (estimates from the pilot, not measured on clients' channels): the hourly tabs and posts about 4 requests
  an hour per channel; the extra comment scans about 4 to 9. Tier A itself is about 35 to 70, for a channel that wasn't in it.
- **Confidential:** which accounts clients watch is never logged. The log and the metrics hold counts:
  `yt_hot_channels`, `yt_hot_channels_cap` and `yt_account_requests_total{result}` (`hot`, `released`, `unchanged`,
  `unlisted`, `over_cap`, `ignored`, `other_platform`, `invalid`). They are kept in their own table (`hot_channels`), which no
  event carries.

## 32. A video's numbers from its comment check's page

A comment check opens the video's watch page first, and that page has the views, likes and comment count that the video's own
refresh asks YouTube for again. `worker.commentPageNumbers` says what is done with them (the owner, 26 December: "take a video's
numbers from the page the comment check already opens, in compare mode first"):

- **`off`** (the default): nothing.
- **`compare`** (the production values): the page's numbers are compared with the video's own last reading, when that is at most
  10 minutes old, and the result is counted. No extra request, and nothing stored or scheduled changes. A video's first reading
  is left out: its views come from the player. So are the numbers the channel's feed gives, which can lag (`36f99d7` still
  compared with those: its `yt_comment_page_compare_total` says nothing about new videos).
- **`on`**: the page is stored as a reading of the video, exactly as its own refresh stores it, and that refresh then comes an
  interval later. Comment checks and full re-reads (sweeps) both do it. Its events look the same (crawl mode `REFRESH`); only
  their job ID names the comment check.

**When the page isn't used, even with `on`,** the video's own refresh stays as it is and nothing is stored from the page:
- a number is missing or rounded on it ("1.2K"), so a missing number is never stored as 0. One exception: YouTube shows no
  comment count on a video without comments, and the video's own refresh finds none either. So a missing comment count is no
  reason when no reading of the video ever showed one and yts holds no comment of it (the master's yes, 26 December: of 17,806
  videos checked in 24 hours 6,551 had no count, and yts held no comment of 6,524 of those);
- the page is partial (no title, or no channel), or comments were turned on or off since the last reading;
- the video is live or about to start, still needs the player (its first reading, or no category in its first week), or was read
  a moment ago (less than a tenth of its interval);
- its next reading isn't an ordinary refresh: a first reading, a check-now, one that runs now, a dead job, or none at all;
- storing it fails: the comment check goes on, and the log says so.

**What it changes in timing, with `on`:** a refresh that would come just before the video's next comment check waits for it, at
most a tenth of its interval (3 minutes of a half-hourly one), and runs a second after it if the page wasn't used. Without that,
a video with both every 6 hours would be read by its own refresh seconds before each comment check, and nothing would be saved.
Otherwise a video is read as often as now, or more often.

**Before switching it on,** read a day of `compare`. In Prometheus, how the numbers compare:

```
sum by (type, field, result) (increase(yt_comment_page_compare_total{gap="0-2m"}[24h]))
```

`type` is `video`, `short`, `live` (live or about to start), `was_live` or `comments_off`; `field` is `views`, `likes` or
`comments`; `gap` is how old the reading was (`0-2m` or `2-10m`). `result`:
- `same`, and `close` (within 2% or 5: what a few minutes can add);
- `differs`: more than that. For `likes` and `comments` it should be close to none at `0-2m` for `video`, `short`, `was_live` and
  `comments_off`; if it is more than about 1 in 100, tell yts's session before switching on. **`views` differ more often,** about
  2 in 100 (the day before 27 December: 99 of 4,216 at `0-2m`, with likes and comments never), and no more often after 10 minutes
  than after 2. That is no fault in reading: the video's own refresh sends the same request and reads it with the same code, and
  its own readings go down in the same way (below);
- `missing` (from the page only), `rounded` (on the page), `extra` (missing from the reading only), `absent` (from both). With
  `on` the first two keep the separate refresh. `absent` for `comments` is mostly videos without comments.

And how many pages could be used, by reason:

```
sum by (type, result) (increase(yt_comment_page_numbers_total[24h]))
```

`usable` in compare mode, `taken` with `on`; `no_count_either`, which is used the same way, for a video that never had a
comment count; or why not (`no_refresh`, `live`, `player`, `partial`, `views_missing`, `views_rounded` and the same for likes
and comments, `comments_switched`, `just_read`, `suppressed`, `error`). `error` should be 0. The share that saves a request is
`usable` and `no_count_either` together. Both counters start again at 0 when the worker restarts; they name no channel or
video.

**Can a view count be lower than the one before?** Yes, with `on` or without: YouTube's answers sometimes hold an older count, and
yts stores what it reads. How often, in the last 24 hours (read-only; without the numbers of the channels' feeds):

```sql
SET statement_timeout = '60s';
SELECT CASE WHEN gap < interval '15 minutes' THEN '0-15m' WHEN gap < interval '45 minutes' THEN '15-45m' ELSE '45m-7h' END AS gap,
       count(*) AS pairs,
       count(*) FILTER (WHERE views < was) AS lower,
       count(*) FILTER (WHERE was - views > greatest(5, was / 50)) AS clearly_lower,
       count(*) FILTER (WHERE views - was > greatest(5, was / 50)) AS clearly_higher,
       count(*) FILTER (WHERE was - views > greatest(5, was / 50) AND likes_min < likes_was) AS clearly_lower_likes_too
FROM (SELECT views, likes_min, taken_at - lag(taken_at) OVER w AS gap, lag(views) OVER w AS was, lag(likes_min) OVER w AS likes_was
      FROM video_snapshots WHERE taken_at > now() - interval '24 hours' AND comments_min IS NOT NULL AND live_viewers IS NULL
      WINDOW w AS (PARTITION BY video_id ORDER BY taken_at)) s
WHERE was IS NOT NULL AND gap < interval '7 hours' GROUP BY 1 ORDER BY 1;
```

`clearly_lower` is by more than 2% and 5 views. In the 24 hours before `on` (27 December, 05:54): 686 of 80,205 pairs that were
15 to 45 minutes apart (0.86%), in 159 of them with fewer likes too; 31 of 81,051 further apart (0.04%). After a day of `on` the
shares should be about the same. If they are clearly higher, go back to `compare`. In the 24 hours to 08:12 on 28 December, all with
`on`: 550 of 77,967 (0.71%), in 131 of them with fewer likes too, and 61 of 95,053 further apart (0.06%). Together 0.35%, before
0.44%.

**To switch it on or off:** set `worker.commentPageNumbers` and deploy (the worker restarts). An unquoted `on` or `off`, which
YAML reads as true or false, works too. Going back to `compare` or `off` needs nothing else: each video's own refresh is still in
the queue, at most an interval and a tenth away.

**After switching it on:** the videos' own refreshes fall while `comments` stays as it is. **All `video` jobs together needn't
fall:** first readings of older videos (P3) take the room that becomes free. This tells the two apart, hour by hour (read-only;
about 2 seconds on 1.6 million readings):

```sql
SET statement_timeout = '60s';
WITH first AS (
  SELECT date_trunc('hour', at) AS hour, count(*) AS n
  FROM (SELECT video_id, min(taken_at) AS at FROM video_snapshots GROUP BY 1) x GROUP BY 1)
SELECT to_char(v.hour AT TIME ZONE 'Asia/Baghdad', 'DD Mon HH24:MI') AS iraq_hour, v.jobs AS video_jobs,
       COALESCE(f.n, 0) AS first_readings, v.jobs - COALESCE(f.n, 0) AS refreshes, v.requests AS video_requests,
       c.jobs AS comment_jobs, c.requests AS comment_requests
FROM usage_hourly v LEFT JOIN first f ON f.hour = v.hour
     LEFT JOIN usage_hourly c ON c.hour = v.hour AND c.kind = 'comments'
WHERE v.kind = 'video' AND v.hour >= now() - interval '42 hours' ORDER BY v.hour;
```

`refreshes` is what `on` saves. Compare the same hours of two days, as the refreshes of a day's videos come in waves. Pages that a
first reading of comments or a full re-read opens count as `taken` too, but mostly replace no refresh that was due.

The capacity plan counts a video's refreshes as they really come: none where a comment check's page stands for them.

**Reading tier A's videos less often (`worker.refreshNew`, `worker.refreshMonth`; approved by the owner, 2 January).** Comment checks run every hour
on a tier A video under 2 days old, and once a day on one of 7 to 30 days, and their page is a reading too. So about half of the
readings of the new ones, and 3 of 4 of the older ones, are requests of their own:

| Value | Videos of tier A | Today | May be | Saves a day, calculated (1 January) |
|---|---|---|---|---|
| `worker.refreshNew` | under 2 days old | `30m` | `1h` | 168,000 requests |
| `worker.refreshMonth` | 7 to 30 days old | `6h` | `12h` or `24h` | 181,000 or 271,600 requests |

That is of 1.96 million requests a day. **What it costs:** numbers between two readings are not there any more. Had the values in
between been guessed from the readings left, views would have been off by 0.02% for half of them and 0.44% for 1 in 20 with
`refreshMonth: 24h`, and by 0.13% and 7.3% (67 views) with `refreshNew: 1h` (counted on the day before). A removed video or a changed
title is noticed that much later: up to a day instead of 6 hours at 7 to 30 days, and up to an hour instead of half an hour when
new. The same holds for a category or an exact date that is read again because it was missing.

**It never holds for** the channels that clients watch (§31), a stream about to start, or any other tier or age. The defaults are
today's readings.

**To switch:** set the value and deploy. Each video takes the new interval at its next reading, so the saving is complete after one old
interval, and going back takes one new interval. It shows in the `refreshes` of the query above. With `worker.commentPageNumbers` off
or in `compare` it saves the same share of the videos' own readings, but each reading left is a request of its own.

## 33. Videos that are about Iraq only by their tags

A video is marked relevant when its title, description or tags match the keywords. The tags come only from the player, which is
asked at a video's first reading. Until 26 December every reading matched on what it had read itself, so a video that only its
tags tie to Iraq lost the mark, and its matched keywords, at its second reading. Now every reading matches on what is stored
after it: a reading without the player uses the tags stored before, and a page without a description the description stored
before. When the player says the tags changed, the new ones count.

(After the keywords themselves changed, `ytcollect keywords remark` marks the stored videos anew without waiting; §40.)

**The marks that were lost come back at each video's next reading,** without an extra request. In tiers A and B that is within
half a day for a video under 30 days old, a week under a year, a month after that. Its `content.post` event then goes out again
with the keywords, and a `video.relevant` webhook, where one is configured, a second time.

**How many are lost,** as counts (read-only; about 3 seconds on 200,000 videos). `webhook_events` has a row for every time a
video became relevant, also when no webhook is configured:

```sql
WITH marked AS (
  SELECT entity_id AS id, max(created_at) AS at FROM webhook_events WHERE type = 'video.relevant' GROUP BY 1
), lost AS (
  SELECT c.kind, v.removed_at, s.due_at,
         EXISTS (SELECT 1 FROM video_changes ch WHERE ch.video_id = v.id AND ch.changed_at > m.at
                 AND ch.field IN ('title', 'description', 'tags')) AS edited
  FROM marked m JOIN videos v ON v.id = m.id JOIN channels c ON c.id = v.channel_id
       LEFT JOIN schedule s ON s.kind = 'video' AND s.entity_id = v.id AND s.dead_at IS NULL
  WHERE NOT v.relevant AND cardinality(v.tags) > 0 AND c.status = 'listed'
)
SELECT kind AS channels, count(*) FILTER (WHERE NOT edited) AS lost_by_tags,
       count(*) FILTER (WHERE NOT edited AND removed_at IS NULL AND due_at <= now() + interval '1 day') AS back_within_a_day,
       count(*) FILTER (WHERE NOT edited AND removed_at IS NULL AND due_at > now() + interval '1 day'
                        AND due_at <= now() + interval '8 days') AS back_within_8_days,
       count(*) FILTER (WHERE NOT edited AND removed_at IS NULL AND due_at > now() + interval '8 days') AS back_later,
       count(*) FILTER (WHERE NOT edited AND removed_at IS NULL AND due_at IS NULL) AS no_reading_left,
       count(*) FILTER (WHERE NOT edited AND removed_at IS NOT NULL) AS removed,
       count(*) FILTER (WHERE edited) AS text_changed_since
FROM lost GROUP BY 1 ORDER BY 1;
```

- `lost_by_tags`: had the mark, lost it, and its title, description and tags haven't changed since. A keyword that was switched
  off since counts here too, and those marks don't come back.
- `back_…`: when the next reading is due, which gives the mark back. `no_reading_left`: none is planned. `removed`: gone from
  YouTube, so never read again.
- `text_changed_since`: an edit may have ended the mark, rightly.

Run it again a week after the fix is live: `lost_by_tags` should be close to `removed`. **At 04:33 on 26 December** (Iraq time),
five minutes after the fix went live, the master counted 7,097, all in channels collected in full: 7,009 due back within a day,
83 within 8 days, 5 removed, and none without a reading.

**If `no_reading_left` isn't 0:** those are in channels collected only for what matches, where losing the mark also ended the
video's own readings. This gives each of them one reading (one request each); the ones that match go on as before:

```sql
INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at)
SELECT 'video', v.id, v.channel_id, 2, now()
FROM videos v JOIN channels c ON c.id = v.channel_id
WHERE NOT v.relevant AND cardinality(v.tags) > 0 AND v.removed_at IS NULL AND c.status = 'listed'
  AND EXISTS (SELECT 1 FROM webhook_events e WHERE e.type = 'video.relevant' AND e.entity_id = v.id)
ON CONFLICT (kind, entity_id) DO NOTHING;
```

**What this doesn't change:** in a channel collected only for what matches, a new upload is opened when its title or its
description in the feed matches, or when a search finds it. Its tags can't be seen before it is opened, so one that matches only
by its tags is noted and not collected, unless a search finds it.

## 34. Comment checks: how many find nothing new, and lighter ones

A check of a video's comments opens the video's page first, and that page shows YouTube's comment count. It then reads the
comment section, usually 2 or 3 requests more. Since the release with migration `0041` every such check is counted by what the
count said and by what the check then found. With these numbers the owner decided (29 December: "yes, use the lighter comment
checks") that a check may stop at the page when the count says nothing is new.

**Lighter checks** (`worker.lightCommentChecks`, a list of tiers, for example `[A]` or `[A, B]`; empty, the default: every check
is full). In those tiers a check stops at the page, 1 request instead of 3 or 4, when the page shows exactly the count of the
last full check, or no count and yts holds no comment of the video. It is always a full check:
- when the last full one is a day old, or would be before the next check comes: a week for videos over 7 days old. A check runs
  a little after its time, so it can be up to an hour more, and as late as the queue is. So a comment that the count doesn't
  show, an edit and a comment's new likes come after a day (a week) at most;
- on videos over 30 days old, and wherever checks are a day (a week) apart anyway, as in tier C after the second day;
- when the count is rounded ("1.2K"), gone although comments are held, or was not exact last time;
- after a full check that found something new under an unchanged count: YouTube's count lags on that video;
- on the channels that clients watch, which have a setting of their own (§31).

The video's own numbers still come from the page (§32), at every check. `synced_at` in the video's coverage stays at the last
full check, so it can be a day (a week) old while the video is checked every hour.

**After switching a tier on,** a day later:

```
sum by (tier, age, count) (increase(yt_comment_checks_stopped_total[24h]))
```

These are the checks that stopped. They are not in `yt_comment_checks_total`, which counts full checks alone; their page is in
`yt_comment_check_requests_total{part="page"}`. Then compare with the day before:

```
sum by (tier, kind) (increase(yt_comment_check_new_total{count!~"first.*"}[24h]))
```

It should stay about the same: what is found later is still found. A clear drop in that tier, without fewer new videos, means
that something is missed: take the tier out of the list and deploy. Nothing is lost by that; the next checks are full.

**What the page's count said, and what the check found,** in the last 24 hours:

```
sum by (tier, age, count, new) (increase(yt_comment_checks_total[24h]))
```

- `age` is the video's, by the steps of the check's interval: `0-2d`, `2-7d`, `7-30d`, `30d+`; `no_date` for one without a date.
- `new`: `comments` (at least one new comment), `replies` (only replies were new) or `no`. New means that yts didn't hold it.
- `count`:
  - `same`: the exact count of the last check. `none`: no count on the page, and yts holds no comment of the video. With
    `new="no"` the check could have stopped at the page; with anything else, stopping would have delayed what it found. In a
    tier with lighter checks, these are the full checks of the day or week, and something new was found that late.
  - `changed`: another count. With `new="no"`, a comment was deleted, or the new one is a reply that a check doesn't reach: it
    reads replies only in the threads of its first pages.
  - `gone`: no count, although yts holds comments of the video. `rounded` ("1.2K"): says nothing. `unknown`: no exact count from
    an earlier check to compare with, as at every video's first check after the release. `off`: comments are switched off, and
    the check ends at the page by itself.
  - `first` and `first_none`: a video's first reading, with a count on the page and without.

The full re-reads at 7 and 30 days (job kind `sweep`) aren't counted here, nor are community posts.

**The requests that stopping would save** at most, in a tier without lighter checks, beside all requests of these checks
(`part="page"` is the page, `rest` everything after it):

```
sum by (tier, age, count) (increase(yt_comment_check_requests_total{part="rest"}[24h]))
```

**How much stopping would have delayed,** comments and replies apart:

```
sum by (tier, age, count, kind) (increase(yt_comment_check_new_total{count=~"same|none"}[24h]))
```

**And for how long:** for each check that found something new under an unchanged count, whether the count had moved at the
video's next check. `next="changed"`: a check that stops would have found it one check later. `next="same"`: not even then, so
only a later check or a full re-read would. `other`: the next count was rounded, or comments were switched off.

```
sum by (tier, age, new, next) (yt_comment_count_late_total)
```

This one has no `increase`: Prometheus leaves out the first value of a new series, and these are rare. It counts from the
worker's last start.

**When to read them:** after a day for tier A, two for tier B. A video over 30 days old is checked once a month, so `30d+` says
`unknown` for the first month. The counters start again at 0 when the worker restarts, and name no channel or video. The counts
themselves are in `comment_counts`, one row per video (0 when the page showed none), which no event carries.
`yt_comment_count_checks_total` (§31) goes on as before.

**Short lists are asked for once.** YouTube's first answer to a comment list brings its header and a first page in YouTube's own
order. yts then asked for the same list again, newest first. Where the first answer already holds every comment, it doesn't any more:
there is no further page, and its comments with their replies are as many as YouTube shows (or none, and no number is shown). About
88% of the videos have 20 comments or fewer. It holds for checks, first readings, full re-reads and community posts. Nothing is left
out: the same comments are stored, in one request less.

One such list in 20, and the first after a start, is asked for twice all the same. Should newest first then show a comment that is
over 10 minutes old and wasn't in the first answer, every list is read twice again for a day, with a warning in the log.

```
sum by (type, result) (increase(yt_comment_first_page_total[24h]))
```

`all`: asked for once. `checked`: asked for twice, nothing was missing. `missed`: something was; should be 0, tell yts's session if it
isn't. `more`: there are further pages. `count`: YouTube shows another number than the first answer holds. `type` is `video` or `post`.

`yt_comment_newest_link_total` only counts, for a later saving: whether the video's own page already carries the link to the newest
comments (`on_page="yes"`), which would make the list's first answer unnecessary on longer lists too.

## 35. One ranking of the channels discovery finds

The owner, 26 December: "make sure that the list is an overall ranking not ranked per each day and pick the top from that list".

**Why:** on 26 December 57,673 channels waited for their check and none had been checked: the check comes behind all older
work of tiers A and B (P3). Without the settings below they would all be checked once that work is done, and every accepted
one followed at once.

| Value | Off (default) | What it does |
|---|---|---|
| `discovery.ranked` | `false` | `true`: a check lists nothing; an accepted channel waits in the ranking |
| `discovery.checksPerDay` | `0` | This many checks a day run ahead of older work (P1), spread over the day; at most 20,000 |
| `discovery.followPerDay` | `0` | This many channels a day are followed, from the top of the ranking, spread over the day |
| `discovery.followMinScore` | `0.5` | New finds with a lower follow score wait, however few are above it |
| `discovery.ownerShare` | `0.5` | The share of the places for the owner's own lists, while any of them wait |
| `discovery.keywordsAloneLast` | `false` | `true`: new finds that only keywords tie to Iraq are followed after all others |

The chart refuses the numbers without `ranked: true`.

- **What is checked first:** handles and links that still have to be resolved to a channel (job `handin`, §23 and §24;
  197 waited on 26 December), then channels never checked, in analysis's order (high first, low last; §30), those found
  most often first. A check takes about 3 requests: 480 a day are 60 an hour, 4,800 are 600, 20,000 are 2,500. Checks that wait at
  P1 count, at most an hour's worth, so they never pile up there. About 12,800 new channels are found a day (26 December).
- **A check that couldn't read everything never turns a channel down.** It reads the channel's page, its About panel (the
  country) and its Videos tab. When the panel or the tab can't be read, the job fails, is tried again later, and the candidate stays
  as it was; after 6 failures it is dead (`ytcollect jobs dead` says why) until it is requeued. What was read may still accept
  the channel; it is then checked again after a day, as its place may be too low. Before this version such a
  channel would have been turned down for 90 days; on 27 December it had happened to none.
- **The place in the ranking** (follow score, 0 to 1): the channel score (§28) times its relevance to Iraq (§28's relevance
  part). The channel score alone is mostly size. With uploads every week:
  - an Iraqi channel of 100,000 subscribers has 0.83, one of 1,000 has 0.66;
  - a foreign channel of 10 million with half that relevance has 0.45. It is ranked, and not followed at the minimum of 0.5.
- **One list:** it holds every accepted channel, whatever day it was checked. A day may bring many good ones or none; the best
  that wait are followed. Every waiting channel is checked again after 30 days, in spare time.
- **How they are followed:** in tier C at most. The weekly scoring and a mention channel's move to full collection don't lift
  them above C. By hand (`ytcollect channels set`), or when a client watches one (§31), a channel goes up as before.
- **The owner's own lists** (the owner's choice, 26 December: at least half of each day's number) can wait in the same
  ranking instead of being listed at once:

```bash
ytcollect channels import -ranked -kind core -tier C -reason "list C" c.txt
```

```bash
ytcollect channels import -ranked -kind mention -tier M -added-by discovery -reason "found in November" mention.txt
```

  - **Set `discovery.ranked: true` first.** Without it each channel is listed at its check, as the list has it.
  - They are checked first, then followed best first, and **every one is followed in the end**: there is no minimum for them,
    and a check that finds nothing about Iraq doesn't turn them down. Only a channel that no longer exists drops out.
  - They get `ownerShare` of the places while any of them wait. A side with nobody ready leaves its places to the other.
  - Each is followed as the list has it. One that discovery had found as a mention channel is followed in full when its check
    says so (10%, §21); a mention channel the owner chose stays one.
  - A channel already listed stays as it is. One that somebody unlisted is refused, with the reason under `ytcollect health`.
  - Importing the same list without `-ranked` lists its channels at once, as before.
- **New finds that only keywords tie to Iraq** (on 2 January 860 of the 3,151 waiting with 0.7 or more, and 28 of the first 75): with
  `discovery.keywordsAloneLast: true` they come after all whose country, phone number, dialect or Kurdish writing ties them to
  Iraq too, each group by score. Nobody is left out, and the owner's lists keep their own order.
- **Never followed:** a channel somebody unlisted, and an erased one.
- **It pauses by itself** while there is no room for more channels; what is already followed comes first. So `followPerDay` is the
  most a day, and channels come in as fast as the set-up takes them. A pause isn't made up for: at most an hour's share follows
  at once. It pauses while one of these is true:
  - more than 100 jobs at P0 to P2 are over 30 minutes late (`yt_discovery_late_jobs`);
  - more than 10,000 first readings wait, of the past videos and comments of channels followed before
    (`yt_discovery_first_load_jobs`). They run in spare time (P3), so they are never "late". A channel whose backfill hasn't run
    counts as 600. About 3,000 an hour got done on 29 December, so 10,000 are some hours of work;
  - the last two hourly plans both slowed refreshes down (`yt_capacity_stretch` above 1, or above `scheduler.minStretch`): the
    schedule asks for more than the IPs make. This one doesn't pass by itself as a rule. Make room (§7) or follow no more.
- **What a channel costs (the master's counts, 29 December, 18:10, of the first 66):** once about 10 requests for each past video
  (its page, the player and all its comments), 627 videos a channel. For good, by calculation, (83 x uploads a day + 10) / 24
  requests an hour in tier C: 8 at 2 uploads a day, 14 at 4, 28 at 8.
- **The official API's search titles** don't count towards a decision, with or without the ranking. Its first look (§36, off by
  default) sets only the order of the checks.
- **The planner** counts the checks at their pace. The ones that wait count as spare-time work, so they don't slow tier C.
- **Events:** no contract change. A waiting candidate goes out as pending with its relevance; when it is followed, as added,
  decided at that time.

**What to watch:**

- `yt_discovery_checked_24h{result}`: checks in the last 24 hours (`accepted`, `no_match`, `gone`, `listed`);
- `yt_discovery_ranking{list,kind,score}`: channels waiting, by follow score in tenths; `list` is `owner` or `found`;
- `yt_discovery_owner_unchecked`: channels of the owner's lists that still wait for their check;
- `yt_discovery_followed_24h{list}`: channels followed from the ranking in the last 24 hours;
- `yt_discovery_follow_paused` (1 while it pauses), with its three reasons: `yt_discovery_late_jobs` over 100,
  `yt_discovery_first_load_jobs` over 10,000, `yt_capacity_stretch` above 1 in two plans in a row. Look at them before switching
  following on: it would pause at once.

**The top of the list,** before anything is followed (`ytcollect` isn't needed; read-only):

```sql
SELECT round(follow_score::numeric, 2) AS score, list_kind IS NOT NULL AS owner, title, subscribers, follow_kind, decision,
       'https://www.youtube.com/channel/' || channel_id AS page
FROM candidates WHERE status = 'checked' ORDER BY follow_score DESC, hits DESC, channel_id LIMIT 100;
```

**The ranking in groups,** without names, for the choice of how many to follow and from which score (read-only):

```sql
SELECT CASE WHEN list_kind IS NULL THEN 'found' ELSE 'owner' END AS list,
       CASE WHEN follow_score >= 0.8 THEN 'a 0.8 and more' WHEN follow_score >= 0.7 THEN 'b 0.7 to 0.8' WHEN follow_score >= 0.6 THEN 'c 0.6 to 0.7'
            WHEN follow_score >= 0.5 THEN 'd 0.5 to 0.6' WHEN follow_score >= 0.3 THEN 'e 0.3 to 0.5' ELSE 'f under 0.3' END AS score,
       count(*) AS channels, count(*) FILTER (WHERE follow_kind = 'core') AS in_full,
       count(*) FILTER (WHERE decision LIKE 'core: country is Iraq%') AS country_iraq,
       count(*) FILTER (WHERE decision LIKE 'core: %recent items match') AS recent_videos,
       count(*) FILTER (WHERE decision LIKE 'core: the channel''s own page%') AS own_page,
       count(*) FILTER (WHERE subscribers >= 1000000) AS over_1m, count(*) FILTER (WHERE subscribers >= 100000 AND subscribers < 1000000) AS over_100k,
       count(*) FILTER (WHERE subscribers >= 10000 AND subscribers < 100000) AS over_10k, count(*) FILTER (WHERE COALESCE(subscribers, 0) < 10000) AS smaller
FROM candidates WHERE status = 'checked' GROUP BY 1, 2 ORDER BY 1 DESC, 2;
```

`in_full` channels would be collected in full, the others only for what matches. The three reasons (`country_iraq`,
`recent_videos`, `own_page`) say why a channel is taken in full; the rest are on the owner's list or have single matching videos.

**To stop following,** set `discovery.followPerDay: 0`; the ranking goes on. Don't set `ranked: false` while channels wait:
each would be followed at once at its next check. Channels already followed stay; `ytcollect
channels unlist` takes one off.

## 36. The official API beside the website

The owner, 26 December: "Use it wherever it speeds things up, keep all the other methods, and keep the website as the backup."
Google's approval text isn't in the repository or with yts's session; the owner gave the go-ahead for the approval they have.
Every use is off until its value is set.

**Only for finding and reviewing channels** (the owner, 29 December, D-171): "use the official api for getting new channels and
reviewing the channels only and the channels that are approved by the review stays in the list and then the posts gets collected
using our standard method not api, this way we avoid any possible issue with google".

- **In use:** searches and the most-popular chart (they find channels), the first look at channels, and the review (both below).
- **What a search or the chart shows of a channel already followed** is no longer stored or read because of it. Its uploads are
  found on the website: feeds, tab checks, website searches. Videos stored that way before stay, and are read on the website.
- **To stay off:** `api.commentCounts` (below) and `api.videoLooks` (§37), both about videos. They are kept as a record of what was
  measured. Don't switch them on without a new word from the owner.

**Units.** Google counts searches apart: 100 a day, which yts uses since long (§3, §25). All other methods share 10,000 units a
day, from midnight to midnight US Pacific time (11:00 in Iraq in winter, 10:00 in summer). `api.unitsPerDay` (9,500) is yts's
limit for them; the hourly most-popular chart takes about 100 of the rest. When Google raises the allowance, raise the value.

**The first look** (`api.firstLook: true`; it needs `discovery.checksPerDay` above 0 and the key):

- The job `look` (entity `candidates`, P1) asks the API for the channels that wait for their check, 50 for one unit, those found
  most often first: 500 a minute while many wait, then every 10 minutes. The 58,641 that waited on 26 December take about 1,200
  units and 2 hours; new ones about 300 units a day.
- It estimates the follow score that a check would give (§35): size, country, words about Iraq on the channel's page, and how
  many of its uploads the website's searches found with such words.
- **Only the order of the checks comes from it.** After hand-ins, the owner's lists and analysis's bands, the best go first. The
  check itself reads the website and decides, as without the API. A channel the API doesn't know goes last.
- A channel without a first look has its place in the middle (0.25): behind those that name Iraq as their country.
- The score and its time are all that is stored. They are in no event, and are cleared after 30 days.

**The review of channels** (`api.channelReview`: `off`, the default, or `compare`; it needs `discovery.ranked` and the key):

- The job `review` (entity `candidates`, P1) asks the API for a channel's page (50 for one unit) and for its latest 50 uploads,
  with titles and exact dates (one unit a channel). It decides by the same rules as the website's check: followed in full, for what
  matches only, or not at all, with the same scores (§35).
- **`compare`: nothing follows from it.** It reviews the 3,000 channels that the website's check decided last, in the last 7 days
  at most, 50 a minute: about 3,060 units and a little over an hour by calculation. The owner's lists stay out, as they are
  followed whatever a check finds. Every check runs as before.
- **What differs by design:** the check sees up to 30 regular videos with rough dates ("3 weeks ago"), the review up to 50 uploads
  of all kinds, Shorts and streams too.
- The outcome is all that is stored, in the table `api_reviews`: the kind, the scores, the reason, how many uploads it saw. No title
  or description; no event. It is deleted after 30 days.
- When a channel has no list of uploads that the API shows, the review goes by its page, and `uploads` is empty.

**How well the two agree** (read-only; counts only). First, what each says, and which channels reach 0.7, the least score that is
followed:

```sql
SELECT CASE WHEN c.decision = 'channel not found' THEN 'gone' WHEN c.status = 'no_match' THEN 'no_match' ELSE c.follow_kind END AS website,
       CASE WHEN a.decision = 'channel not found' THEN 'gone' ELSE COALESCE(a.kind, 'no_match') END AS api,
       count(*) AS channels,
       count(*) FILTER (WHERE c.status <> 'no_match' AND c.follow_score >= 0.7) AS website_follows,
       count(*) FILTER (WHERE a.kind IS NOT NULL AND a.follow_score >= 0.7) AS api_follows,
       count(*) FILTER (WHERE c.status <> 'no_match' AND c.follow_score >= 0.7 AND a.kind IS NOT NULL AND a.follow_score >= 0.7) AS both_follow,
       round(avg(abs(a.follow_score - c.follow_score)) FILTER (WHERE c.status <> 'no_match')::numeric, 3) AS mean_difference,
       count(*) FILTER (WHERE a.uploads IS NULL) AS no_list
FROM api_reviews a JOIN candidates c USING (channel_id) GROUP BY 1, 2 ORDER BY 3 DESC;
```

Then why they differ:

```sql
SELECT regexp_replace(c.decision, '[0-9]+', 'N', 'g') AS website_says, regexp_replace(COALESCE(a.kind || ': ', '') || a.decision, '[0-9]+', 'N', 'g') AS api_says,
       count(*) AS channels, round(avg(a.uploads)) AS uploads,
       count(*) FILTER (WHERE a.kind IS NOT NULL AND a.follow_score >= 0.7) AS api_follows
FROM api_reviews a JOIN candidates c USING (channel_id)
WHERE COALESCE(a.kind, '') <> CASE WHEN c.status = 'no_match' THEN '' ELSE COALESCE(c.follow_kind, '') END
GROUP BY 1, 2 ORDER BY 3 DESC LIMIT 20;
```

The review may decide by itself (a later step, `on`) when it follows at least 95 of 100 channels that the website's check would
follow, and when those that only the review would follow are explained by what it sees more of (Shorts, 50 uploads).

**Comment counts** (`api.commentCounts: compare`; it needs the key). Off since 29 December, to stay off (D-171, above):

- Every 2 minutes the job `counts` (entity `comments`, P1) asks for the views, likes and comment counts of the videos whose
  comment checks come in the next 4 minutes, 50 for one unit. With a backlog, those of the 1,000 checks that the queue takes
  next. About 3,000 units a day for the checks of 26 December. A video's first reading and spare-time work are left out.
- **It only compares.** Every check runs as before. The numbers are in the table `api_counts`, one row per video, in no event;
  they are no reading of the video, and are deleted 30 days after the last time they were read.
- It answers one question: could a check be left out when the API's count is the one of the check before? That would save all
  of its requests, where stopping at the page (§34) saves about 3 of 4. **Leaving checks out isn't built, and is the owner's
  decision.**

What the API's count said, and what the check then found:

```
sum by (tier, age, count, new) (increase(yt_api_comment_checks_total[24h]))
```

`age` and `new` are those of §34. `count`: `same` or `changed` against the API's count at the last check, `unknown` without one
from before, `absent` when the API gives none (comments off, or the video is gone), `unasked` when it wasn't asked in the 15
minutes before. `same` with `new="no"` is a check that could have been left out; `same` with anything else would have been late.
The requests of those checks, all together:

```
sum by (tier, age, count) (increase(yt_api_comment_check_requests_total[24h]))
```

And for how long it would have been late: whether the API's count had moved by the next check (no `increase`, as in §34):

```
sum by (tier, age, new, next) (yt_api_comment_count_late_total)
```

Are the API's numbers those of the website? Beside the page that the check opened minutes later, with the results of §32:

```
sum by (field, gap, result) (increase(yt_api_numbers_compare_total[24h]))
```

**The backup.** When the units are used up, or Google refuses (the key, the quota, too many calls), no call is made for an hour,
or until the next quota day. The checks go on over the website in the order they have. Two alerts say so: `APIUnitsUsedUp`,
`APIRefused`. A fault on Google's side is tried again after 10 minutes. Without numbers from the API, comment checks run as
always.

**What to watch:**

- `yt_discovery_looks{look}`: channels waiting for their check, with (`done`) and without (`waiting`) a first look;
- `yt_discovery_reviews{website,api}`: channels reviewed over the API, by what the website's check and the review say (`core`,
  `mention`, `no_match`, `gone`);
- `yt_api_units_used`, `yt_api_units_cap`, `yt_api_units_refused`.

**Was the order good?** The estimate beside what the check then found (read-only):

```sql
SELECT width_bucket(look_score, 0, 1, 10) / 10.0 AS estimate_up_to,
       count(*) FILTER (WHERE status <> 'listed' OR followed_at IS NOT NULL) AS checked,
       count(*) FILTER (WHERE status = 'checked' OR followed_at IS NOT NULL) AS accepted,
       count(*) FILTER (WHERE (status = 'checked' OR followed_at IS NOT NULL) AND follow_score >= 0.5) AS good,
       round(avg(follow_score)::numeric, 2) AS follow_score,
       count(*) FILTER (WHERE status = 'listed' AND followed_at IS NULL) AS already_followed
FROM candidates WHERE look_score IS NOT NULL AND checked_at > looked_at GROUP BY 1 ORDER BY 1 DESC;
```

`already_followed` are channels that were listed without discovery while they waited, such as those of the owner's lists. Their job
closes them without reading anything, so they say nothing about the order.

**How many good ones wait?** The estimates of the channels that still wait for their check:

```sql
SELECT CASE WHEN looked_at IS NULL THEN 'no look yet' WHEN look_score >= 0.5 THEN 'a 0.5 and more' WHEN look_score >= 0.35 THEN 'b 0.35 to 0.5'
            WHEN look_score >= 0.2 THEN 'c 0.2 to 0.35' WHEN look_score > 0 THEN 'd under 0.2' ELSE 'e 0 (gone or empty)' END AS estimate,
       count(*) AS waiting, count(*) FILTER (WHERE hits >= 3) AS found_3_times, count(c.id) AS already_followed
FROM candidates k LEFT JOIN channels c ON c.id = k.channel_id AND c.status = 'listed' WHERE k.status = 'new' GROUP BY 1 ORDER BY 1;
```

**Why did Google refuse?** The reason it gave:

```sql
SELECT day, used, cap, refused_until, refused_reason FROM api_units ORDER BY day DESC LIMIT 3;
```

**To stop,** set `api.firstLook: false` or `api.commentCounts: off`: the job goes at its next run. The order of what was looked
at stays.

## 37. When a video is gone

A video's own check decides whether it is gone, on the website: a page without a video, twice, an hour apart. Then
`videos.removed_at` is set, the removal goes out (`content.post`, `UNAVAILABLE`), and its checks end. Everything held about it
stays, its comments too. `removed_at` is when yts noticed, which can be later than the removal by as much as the video's
interval: minutes on a new video, a week on one over 30 days old in tiers A, B and M, up to three months on old ones in C and D.

**Its comments** (since 29 December):
- A check or a full re-read of its comments that meets a page without a video neither reads nor misses any comment, and brings
  the video's own check forward to now, at most once an hour. A re-read is tried again a day later.
- Once the video is removed, its comment checks end without a request.
- When the page is there but its comments are switched off, no comment is missed either.

Before, two full re-reads (the 7th and the 30th day) of a video that was gone, or whose comments were switched off, marked all
its comments deleted, one by one. A comment is marked deleted only when two full re-reads of an open comment section don't
find it.

**How often comment checks meet such a page,** in the last 24 hours (`comments` are checks, `sweep` full re-reads):

```
sum by (kind) (increase(yt_comment_checks_gone_total[24h]))
```

A video that comes back is noticed when something reads it again: its own check then clears `removed_at` and starts its comment
checks again.

**When a channel removes many videos at once** (D-168; since 29 December, on the website alone). A channel's own number of videos
is read at each of its checks: every 6 hours in tier A, every day in B, every 3 days in C, every week in D and M (C, D and M
less often while the plan stretches them). When it is lower than at the check before, and by 10 or more with the uploads in
between counted (`yt_channel_videos_fell_total`), the job `missing` (P1) runs once for that channel:

- It reads the channel's lists on the website, Videos, Shorts and Live, about 30 videos a request, back to the oldest video that
  yts holds: about 25 requests for 600 held ones, 200 pages of a list at most.
- Each held video that isn't in them gets its own check at once, 1,000 an hour at most. **The lists never decide:** that check
  does, by two looks an hour apart, as ever. So nearly all removals of one day get a `removed_at` of the day they are noticed.
- Held ones older than the last page read are left to their own checks (`not_reached`). A page that can't be read is no end of a
  list, and a channel page without any tabs is tried again.
- A shortened number ("1.2K videos") after an exact one says nothing, nor does a number that stayed or rose: a busy channel's may
  lag behind its uploads. So a channel that uploads more than it removes starts no look, and neither do fewer than 10 removals.
  Those videos are noticed at their own checks.

What the looks found, and the job's own numbers in the log ("a channel's number of videos fell; its lists were read"):

```
sum by (result) (increase(yt_channel_lists_videos_total[24h]))
```

`missing` videos that turn out to be there cost one request each. If there are many, the lists aren't read right: tell the
yts session. Which days had many removals of one channel (IDs stay on the server; give only counts away):

```sql
SELECT removed_at::date AS day, count(*) FILTER (WHERE n >= 10) AS channels_with_10_or_more, sum(n) AS videos
FROM (SELECT date_trunc('day', removed_at) AS removed_at, channel_id, count(*) AS n FROM videos
      WHERE removed_at > now() - interval '14 days' GROUP BY 1, 2) x GROUP BY 1 ORDER BY 1;
```

**The daily look at every held video** (`api.videoLooks`: `off`, the default, `compare` or `on`; it needs the API key). Off since
29 December, to stay off: the official API is only for finding and reviewing channels (D-171, §36). Its purpose was that a
channel's removal of many older videos shows within about a day and on one date (D-168):

- The job `presence` (entity `videos`, P1) asks the official API once a day for every held video of the followed channels, 50 for
  one unit: 25 calls every 2 minutes, so 200,000 videos take 4,000 units and under 6 hours. Then it waits until a day after it
  began. Videos already gone are asked for too, and so a return is noticed. Left out: videos of mention channels that aren't
  about Iraq, and those never read.
- It uses `videos.batchGetStats` (since June 2026), which leaves private and deleted videos out of its answer. **Google counts it
  apart,** with 10,000 units a day of its own: `api.videoLookUnitsPerDay` (9,500) can't touch those of §36.
- **The API never decides.** With `on`, a video about which it differs gets its own check on the website at once, 2,000 a day at
  most, those not asked yet first. That check decides by two looks an hour apart, as ever. An unlisted video still opens by its
  link, so it isn't gone.
- With `compare` nothing is brought forward. What differs is kept in the table `api_presence`, and what the videos' own checks
  find in their time says who was right.
- When the API was wrong about a video, it isn't asked about again for a week.

**After a day of `compare`,** how the API's answers stand beside what yts holds:

```
sum by (held, api) (increase(yt_api_video_looks_total[24h]))
```

`held="gone"` with `api="there"`: back, or the API is wrong. `held="there"` with `api="gone"`: gone and not noticed yet, or the
API is wrong. Who was right, as far as it is decided (young videos within a day, older ones later; with `on` within hours):

```sql
SELECT CASE WHEN api_has THEN 'held as gone, in the API' ELSE 'held as there, not in the API' END AS difference,
       count(*) AS videos, count(*) FILTER (WHERE was_right) AS api_right, count(*) FILTER (WHERE NOT was_right) AS api_wrong,
       count(*) FILTER (WHERE decided_at IS NULL) AS open
FROM api_presence GROUP BY 1 ORDER BY 1;
```

Switch it `on` when the API is right about nearly all that is decided. The same over time, as a number:
`yt_api_video_looks_decided_total{api,website}`.

**The last pass:** how many videos, how many differed, and from when to when:

```sql
SELECT value FROM settings WHERE key = 'api_presence';
```

**When the units are used up, or Google refuses** (`APIVideoLooksUsedUp`, `APIVideoLooksRefused`;
`yt_api_stats_units_used`, `_cap`, `_refused`), the pass waits where it is and the videos' own checks go on. The reason is in
`SELECT day, used, cap, refused_until, refused_reason FROM api_stats_units ORDER BY day DESC LIMIT 3;`. **To stop,** set
`api.videoLooks: off`: the job goes at its next run, and nothing is lost.

## 38. What the first load of a new channel costs

A new channel's past videos (about 60 days with `worker.backfillDays` 45) are each read once. By the counts of 29 December that is
627 videos a channel and about 10 requests a video. Since 30 December it costs less, in three steps. The figures are calculated,
for a channel in tier C:

| | Requests at once | Later, in spare time |
|---|---|---|
| Before | about 6,000 | |
| Without settings (below) | about 5,000 | |
| And `worker.firstComments: 100` | about 2,500 | about 3,000 |
| And `worker.firstLoadDays: 14` | about 1,000 | about 4,500 |

**Without settings.** Nothing is lost:

- **The page isn't opened twice.** A video's first reading opens its watch page, and so did the first check of its comments. Now
  the worker keeps that page in memory for the check, which comes next in line. After 10 minutes, a restart or a failed check,
  the check opens the page itself, as before. This holds for new uploads too.
- **A page without a comment count means no comments,** for a video over two days old of which yts holds none: the list isn't
  opened, 1 request instead of 3. (Of 26,837 first checks of such videos in 24 hours, 28 December, not one found a comment.) The
  same goes for the full re-read at 7 and 30 days. The video counts as read, with 0 comments, and its later checks go on.

**`worker.firstComments`** (0, the default: everything at once). The first check of a video over 7 days old takes this many of
the newest comments (rounded up to whole pages of about 20) and no replies. Only in tiers C, D and M, and never for a channel that
a client watches.

- **The rest is queued before the check is recorded,** as a full re-read (job `sweep`): for a video under 30 days old the one that
  it has at 30 days anyway (P2), for an older one in spare time (P4), oldest first. Until then `videos.comments_partial` is true,
  the share that is held is in `comments_complete_pct`, and both go out with the video's coverage. The full re-read sets them right.
- A video with fewer comments and no replies is complete at once.
- **At least 60** (less is refused): a later check stops after two pages that yts knows. With more than about 60 new comments between
  two checks, it goes on into the rest. Nothing is lost then either, but it isn't spare time.
- **Spare time comes only when nothing else is due,** so while first loads or refreshes wait, the rest waits too. Set back to 0,
  new first checks read everything, and what is queued stays queued.

**`worker.firstLoadDays`** (0, the default: all at once). Of a new channel's past videos, those older than this many days are read in
spare time (P4), numbers and comments, before the rest above. Same tiers. Until then yts holds of them what the channel's list
shows. A Short's date isn't in the list: it is read at once, and only its comments wait.

What waits in spare time (read-only, no channel names). `sweep` is the rest of the comments, `video` and `comments` are videos over
`firstLoadDays`:

```sql
SET statement_timeout = '60s';
SELECT kind, count(*) AS waiting, min(due_at)::date AS oldest, count(DISTINCT channel_id) AS channels
FROM schedule WHERE priority = 4 AND kind IN ('sweep', 'video', 'comments') AND dead_at IS NULL GROUP BY 1 ORDER BY 1;
```

Is every video whose rest was left queued for it? This must be 0 (a video over the 20,000 of `worker.commentCap` is partial too, and
not counted here):

```sql
SET statement_timeout = '60s';
SELECT count(*) FROM videos v JOIN channels c ON c.id = v.channel_id AND c.status = 'listed'
WHERE v.comments_partial AND v.removed_at IS NULL
  AND (SELECT count(*) FROM comments m WHERE m.parent_id = v.id) < 20000
  AND NOT EXISTS (SELECT 1 FROM schedule s WHERE s.kind = 'sweep' AND s.entity_id = v.id);
```

**Should YouTube change how the page shows the count,** every video would look as if it had no comments. So 1 in 20 of them, and
the first after each start of the worker, is read in full all the same. One comment found there ends the second point for 24
hours, with this warning in the worker's log: "a video whose page shows no comment count has comments". If it comes back day after
day, tell the yts session: the page has changed.

What the first checks of a tier cost, by day (a new channel is in tier C at most). `first`: the page showed a count;
`first_none`: it didn't. `part="page"` is the page, near 0 when it was kept; `rest` is everything after it:

```
sum by (count, part) (increase(yt_comment_check_requests_total{tier="C",count=~"first|first_none"}[24h]))
sum by (count) (increase(yt_comment_checks_total{tier="C",count=~"first|first_none"}[24h]))
```

These should stay at 0. Anything else is a comment on a video over two days old whose page showed no count:

```
sum by (tier, age) (increase(yt_comment_checks_total{count="first_none",new!="no",age!~"0-2d|no_date"}[24h]))
```

## 39. A comment's first text, stored once

`comments` holds each comment as it is now. `comment_versions` holds the texts of comments that changed: the first one, and every
later one. Since January 2027 a comment gets rows there only once it changes (its text, or the mark "(edited)"): then its first text,
with the time it was first seen, and the new one. Before, every comment's first text was stored in both tables, so nearly all of
`comment_versions` was such copies: about 10.8 million rows, about 3 GB (1 January, by calculation). Nothing reads them: for a comment
that never changed, the text in `comments` is its first.

**To remove the copies** (`scheduler.removeFirstTexts`, off): it deletes stored rows, so only with the owner's word. Before, every
worker must run a version that stores a first text once (an older one would bring new copies). Then set it to true and deploy. The
scheduler's task "first comment texts" goes through the table every minute, 1,000 pages at a time: about 4 hours for 10 million rows,
and about 3 GB of WAL. Measured with synthetic comments: one step (50 pages) holds its rows for about 30 ms, and a job that changes one of
these comments waits that long.

It deletes only rows that say nothing `comments` doesn't: version 1 of a comment that is still at version 1, with the same text, the
same mark and the same time. Everything else stays: the texts of comments that changed, and any row that differs. It goes through the
table again until a whole pass finds none, then it stops for good; the value can go back to false.

How far it is (`removed` rows; `done` at the end):

```sql
SELECT value FROM settings WHERE key = 'comment_first_texts';
```

How many copies are left (read-only, a minute or more on the whole table):

```sql
SET statement_timeout = '5min';
SELECT count(*) AS rows, count(*) FILTER (WHERE v.version = 1 AND c.version = 1 AND c.text = v.text AND c.edited = v.edited AND c.first_seen = v.seen_at) AS copies
FROM comment_versions v LEFT JOIN comments c ON c.id = v.comment_id;
```

**To give the room back to the disk,** once it is done: `VACUUM (FULL, VERBOSE) comment_versions;`, as for the outbox (§16). It is
quick then, because few rows are left.

## 40. The keywords yts makes itself

Once a day (scheduler task "keyword suggestions") yts looks at the words of the last 7 days of videos and posts and turns up to 20
into keywords by itself (the owner's D15, 1 November 2026). **Until 2 January** a word qualified when 60 of 100 of its items counted as
about Iraq. That mark comes from the keywords themselves, so once most stored videos carried it, usual words passed, and their videos
counted too. Now a word is judged by who uses it:

- **Two sides.** Iraqi channels are those whose own page says so: the country, an Iraqi phone number, Kurdish writing, or Iraq or
  one of its towns by name. All others are from abroad, except channels with 70 of 100 items about Iraq: they stand on neither side.
  A word in half of a channel's items or more is its own name or rubric, and isn't counted there.
- **A new keyword** must be at least 3 times as frequent at Iraqi channels as at ones from abroad, and at least 3 Iraqi channels must
  use it. It counts only beside another keyword and is never searched. To let one count alone:
  `ytcollect keywords set -ambiguous=false <id>`.
- **Keywords in use are judged once** the same way: those yts made itself, and analysis's discovered terms (§30) that nobody pinned.
  One that isn't 3 times as frequent at Iraqi channels (30 uses and 3 channels from abroad at least, or it stays as it is) counts
  only beside another keyword from then on. Nothing is switched off or deleted. What somebody sets by hand afterwards stays.
- **Never judged:** the owner's list, the built-in keywords, ones added or accepted by hand, and pinned terms.
- The log says how many, never which ("keyword suggestions and precision": `activated`, `general` for its own, `general_discovered` for
  analysis's). `ytcollect keywords suggestions` shows how many times as frequent each suggestion is.

**After keywords changed,** each video and post gets its new mark at its next reading. The ones that aren't read any more keep the
old. This counts how many of the last 28 days would change, by age, without a request to YouTube; it stores nothing:

```bash
ytcollect keywords remark
```

This stores the new marks (`-days 0`: of everything, not only the last 28 days). Each item's next reading then sends its event:

```bash
ytcollect keywords remark -apply
```

This stores them and sends a `content.post` event for each one changed at once, also for those never read again:

```bash
ytcollect keywords remark -apply -events
```

- Agree the number of events with the platform session first. `-events` sends only what that run changes, so a run with `-apply` alone
  before it leaves nothing to send.
- It works through 500 at a time with a pause of 0.2 seconds, and can be stopped and started again at any point. 400,000 videos took 8
  seconds to count in a test.
- A video known only from the official API gets its mark here and no event.
- A video that counts as about Iraq only now, in a channel collected only for what matches, is marked and not opened.
