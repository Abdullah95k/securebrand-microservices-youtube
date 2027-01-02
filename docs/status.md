# yts status

The current state of the YouTube collector, for the owner and the master session. Updated **2 January 2027** (Iraq time).

## Where it stands

- **Collecting again since 23 December, about 04:18 Iraq time (01:18Z), at `7d944e7`,** on the new dedicated server (D-090)
  with a new, empty database. The server's facts here are the master's reports of 23 and 25 December; yts's session can't see
  the server.
  - **Settings:** one worker with `worker.backfillDays=45` (it covers the pause since 15 November), the YouTube Data API key
    present, and `worker.workers=20` since 14:31 on 25 December (10 before). From 17:50 that day it ran `ea7e313` (the
    picture fix and up to 3 jobs at once for one channel), with `worker.channelJobs=3`, `worker.avatarWorkers=1` and
    `worker.imagesPerMinute=60`; thumbnails are still held. `9f869e5` before it (from 15:04). `36f99d7` from about 04:28 on 26
    December (one page for both, comparing only, and the tags fix, both below), and from 05:26 that day `7b9a189` (the same,
    comparing with the right reading and counting videos without comments). From 05:57 on 27 December `5c71cfa`:
    everything merged up to then, with `worker.commentPageNumbers: on`, `worker.workers` 24, `discovery.ranked: true`,
    `discovery.checksPerDay` 480, `discovery.followPerDay` 0, `api.firstLook: true` and `api.commentCounts: compare`.
    From 20:59 on 27 December `41b97df` (the fix of the channel check below), with `discovery.checksPerDay` 4,800.
    **Since 03:49 on 29 December it runs `932a0a1`** (the corrected plan and the lighter comment checks, both below), with
    `scheduler.targetUse` 0.9. **Since 06:12 that day new channels are followed** (`discovery.followPerDay` 150,
    `discovery.ownerShare` 0.5, `discovery.followMinScore` 0.7) and tier A has the lighter checks
    (`worker.lightCommentChecks` `[A]`). Since about 18:55 it runs `ae33354` (the brake on following, below), with
    `discovery.followPerDay` 300 as the most a day. The master switches `api.commentCounts` and `api.videoLooks` off that evening
    (D-171, below). Since about 04:20 on 30 December 30 jobs at once with `scheduler.targetUse` 0.7. **On 30 December, 21:37,
    the master reported `569e8c1` as what runs:** the cheaper first loads (step 1; steps 2 and 3 by their values, below), the
    notice of removed videos and the review over the API (off).
  - **Since about 14:00 on 1 January it runs `cd05de5`** (PR 166, with the owner's word of that day: "yes release the changes"): the
    repair of the scheduler, the plan that counts the jobs, and the settings for the raw uploads, all below. 30 jobs at once,
    `scheduler.targetUse` 0.9, `worker.rawUploads` 4, lighter comment checks in tiers A, B and C. The master's figures of 17:00:
    - **Everything fits again, and no tier is stretched:** the plans of 14:11, 15:12 and 16:15 had room for 68,824, 68,949 and 69,090
      requests an hour, with 63,266, 63,817 and 64,171 asked for. If it grows on like that, following pauses by itself during the night.
    - **No raw answer was dropped** in the first 3 hours (about 9,400 in the 24 hours before). The scheduler uses little memory and hasn't
      restarted since 15:17. The first daily run of `keyword suggestions` with the new code went well in the night (at most 15 MB).
    - **Blocks:** 0.29 per 1,000 requests over 3 hours (the limit for 30 jobs is 0.5 over a day), with 85,550 requests in the last hour.
    - **First loads cost less:** the channels of tier C followed on 29 December took 7,517 requests each in two days, those of 30 December
      3,336 (the release came at 21:37 that day), those of 31 December 1,730 so far. Calculated: 2,500. Their two days end on 2 January.
    - **One warning of the relay (57P05), harmless:** the server had ended a database connection that sat idle, just before yts used it. The
      step ran again a minute later. Fixed (built): yts closes idle connections after 60 to 90 seconds (5 to 6 minutes
      before); the server ends them after 120 (the master's set-up script).
  - **Since 07:56 on 2 January it runs `ec18789`** ([pull request 167](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/167))
    with 36 jobs at once (the owner's yes through the master, 1 January). In the first 20 minutes 37 requests were refused, one per IP, then none of
    28,800 requests. Back to 30 at more than 0.5 blocked requests in 1,000 over a day, more than 1 in an hour, or an IP set aside.
    - **The night before, with 30 jobs (the master's figures, 07:47):** 63,566 requests an hour asked for, room for 71,616, no tier
      stretched, following never paused. 55 blocks in 673,245 requests (0.08 in 1,000), 14 late jobs, none given up, 664 GB of disk free.
    - **The morning with 36 jobs (07:56 to 10:39):** room for about 84,000 requests an hour, 64,321 asked for, 4 late jobs, none given up; 22
      blocks in 92,851 requests in the last hour (0.24 in 1,000; 30 jobs had 0.29 on the afternoon of 1 January).
    - **290 failing jobs at 10:57, nothing to repair:** 271 are pictures every IP was refused, set aside on purpose; 15 met the storage while
      it was away and try again by themselves.
    - **Feeds answering HTTP 503:** 211 checks in 24 hours, 145 of them from 07:45 to 10:45. Each next try worked, so a new upload is noticed
      about 2 minutes later. yts reads the channels' tabs instead at a 404, and for all channels for 30 minutes when more than 20 of the last
      100 feed checks failed. Left as it is (0.2% of the jobs' time); to look at again when the same check fails three times in a row.
  - **Since 10:41 on 2 January it runs `bc53e31`** ([pull request 168](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/168);
    "built with pull request 168" below), with `worker.refreshMonth: 24h` and `worker.refreshNew: 1h` (the owner, 2 January, 01:20: "yes to
    all three") and the daily task `keyword suggestions` paused until pull request 169 is live. By calculation that leaves room for about
    39,600 requests an hour (19,700 before); the full figures come on 3 January.
  - **Next, without a release of its own:** `worker.leaveOutFirstCommentCounts: true` (the master, 2 January). Of 214,545 comment counts in 3
    hours 185,918 (87%) repeated what the comment's own event had just said, about 1.5 million events a day.
  - **New channels followed: 60 a day, all from the owner's lists** (`discovery.followPerDay` 60, `discovery.ownerShare` 1, since 30
    December, while the list of 777 loaded; it is in). 1,965 of the owner's channels and 3,145 found ones with a score of 0.7 or more
    wait. More a day, half of them found ones, once the next point is clear.
  - **Too many videos count as about Iraq (2 January, confirmed by the master's counts).** 53 of 100 videos of the last 7 days carry the mark.
    General words make them, mostly terms analysis discovered by itself (22 keywords, 5,005 videos of 28 days at foreign channels under
    30%) and some yts made itself (11 keywords, 1,371). Without these words 88 foreign channels collected in full would be under the owner's
    10%; they take about 429,000 requests a day. The master blocked 25 of analysis's terms and made 16 of yts's count only beside another
    keyword on 2 January, 09:23. Built for the causes ([pull request 169](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/169),
    not merged; migration `0050`, additions only; no contract change):
    - **Keywords yts makes itself** are now chosen by who uses a word (3 times as frequent at Iraqi channels, 3 of them at least), not by
      a mark the keywords themselves make, and count only beside another keyword. The ones in use are judged once the same way, and so are
      analysis's discovered terms that nobody pinned. Works without a setting. Runbook §40.
    - **`ytcollect keywords remark`** marks the stored videos and posts anew after keywords changed: it counts first, stores with `-apply`,
      and sends events only with `-events`. Runbook §40.
    - **The owner's 10% over a month of uploads, and a way back:** `discovery.shareCheck`, `"off"` by default, `"count"` only measures,
      `"on"` moves channels (waits for the owner's own yes). Never back: the owner's lists, channels set by hand, clients' channels, and
      ones whose own page ties them to Iraq. Runbook §21.
    - **New finds that only keywords tie to Iraq come last:** `discovery.keywordsAloneLast`, off by default (waits for the owner's own yes).
      Runbook §35.
    - **Order after the release:** the daily task again (out of `scheduler.pauseTasks`), then the count of `keywords remark`, the master's
      word on the events, `-apply`, and `discovery.shareCheck: "count"` for a week.
  - **More channels with the 70 IPs we have (the owner, 1 January: "try to find a way to optimize what we have in the best way
    possible as we still need many more pages in the future").** In the 24 hours to that evening yts sent 1,964,662 requests: 736,113
    for comment checks and 685,988 for videos' own readings. By calculation 36 jobs have room for 1,270 more channels of tier C. What
    saves requests, built with pull request 168:
    - **Comment lists that fit on one page are asked for once, not twice.** About 38,000 requests a day, more while new channels load.
      Nothing is lost: the same comments are stored. It checks itself on 1 list in 20. No setting, no migration, no contract
      change. New metrics `yt_comment_first_page_total` and `yt_comment_newest_link_total`. Runbook §34.
    - **Two settings for how often tier A's videos are read for their views, likes and comment count, both approved by the
      owner** (2 January, 01:20) **and live since 10:41 that day:** `worker.refreshMonth`, videos of 7 to 30 days once a day instead of every 6 hours, saves
      271,600 a day; `worker.refreshNew`, videos under 2 days once an hour instead of every half hour, 168,000. Numbers in between
      are then missing, and a removed or renamed video is noticed later. Clients' channels and streams about to start stay as they
      are. No migration, no contract change. Runbook §32.
    - **Room by calculation:** 1,680 channels with the first point and the review over the API, 2,230 with the videos of 7 to 30 days
      too, 2,570 with the new videos as well. 3,131 channels wait at a score of 0.7 or more.
  - **A storage that is off can't cost pictures (built with pull request 168).** Found on 1 January, before the master's planned work on
    Garage: a picture is given up after 5 failures, and a cut connection or HTTP 5xx from the storage counted. Now these, 429
    and 403 don't count any more; a refused connection and no answer never did. Runbook §4.
  - **The alert `APIQuotaExhausted` is taken out (built with pull request 168):** it was raised on every day on which all 95 API searches were used,
    which is the plan. `yt_api_quota_used_units` stays, and so do the alerts for the other units and for refusals.
  - **YouTube's database gets smaller (1 January).** It is the biggest on the server at about 45 GB; about 23 of these can go without
    losing anything collected.
    - **Delivered messages are kept 6 hours instead of 48 (the owner, D-209: "Yes, keep 6 hours"),** about 20 GB. Done
      that evening: `event_outbox` went from 18 GB to 1.9 GB, the room is back on the disk (the master's report, 20:22). The
      chart's own value is 6 hours now too. Runbook §16.
    - **A comment's first text is stored once (built; no migration, no contract change):** it was in `comments` and in
      `comment_versions`. Now `comment_versions` gets a comment's texts, the first included, only once the comment changes. **For
      readers of `comment_versions`:** a comment without rows there never changed. That saves about 0.6 GB a day at today's 2 million new
      comments. Runbook §39.
    - **Waiting for the owner's word:** removing the copies from before, about 3 GB (`scheduler.removeFirstTexts`, off). Only rows that
      say nothing `comments` doesn't; texts of comments that changed stay. Runbook §39.
    - **A new comment can go out once instead of twice (built; off; agreed with the master, 1 January; no contract change):** its
      first likes and replies are in `content.comment` and went out again as `content.metrics`, up to 65% of that topic (calculated: up to
      2 million events a day). With `worker.leaveOutFirstCommentCounts` they don't, where `content.comment` of the same save carries
      them. Changes and the daily repeat go out as before. New metric `yt_outbox_comment_counts_total`. Runbook §16.
  - **The scheduler ran out of memory from about 01:15 on 1 January and restarted about every 5 minutes (75 times until 08:22, the
    master's log).** The daily task `keyword suggestions` held the words of all videos of a week in memory, and every new channel
    brings about 627. Collecting went on: each start still ran the short and hourly tasks. Until the fix is live the task can be
    paused (`scheduler.pauseTasks`). Fixed (live, below): it keeps counts only. Measured with 400,000 synthetic videos: the same result
    with 310 to 520 MB instead of 1,072. Runbook §7.
  - **The plan counts the jobs at once, not only the IPs (1 January, live; the master's yes of 29 December; no migration, no schema
    or contract change):** it takes the smaller of the two limits, by the requests that a busy hour of each kind of job really
    made in the last day. **The jobs are the limit now, not the 70 IPs (the master's figures, 1 January, 09:12):** in 24 hours they
    made 72,685 requests an hour, 78% of the 93,333 that the IPs can make, and 29.7 of the 30 jobs were busy all the time (spare
    time filled too). In the best hours it was about 86,000. So 36 jobs would bring about 14,000 an hour more, by calculation;
    more IPs alone would bring nothing. 36 needs the owner's own yes, and comes up once the scheduler is stable. From 05:02
    on 1 January until the release the schedule asked for more than the old plan allowed (67,725 against 65,333 at 09:05), so
    refreshes of tiers C and D stretched a little and following paused by itself. New metrics `yt_capacity_limit_per_hour` and
    `yt_capacity_recommended_jobs`; the supply is now the smaller limit. Runbook §7. With it, two settings that change nothing
    until they are set:
    - `worker.dbConnections` (4, up to 8), with metrics that say whether jobs wait for a database connection. Runbook §18.
    - `worker.rawUploads` (2, up to 16): raw answers uploaded at once. About 30,000 were dropped in 24 hours before 30 December,
      because the storage was slow (the master's count). Runbook §4.
  - **Raw answers go to Hetzner's storage since the night of 30 December (the owner's D-199; the master's report).** Erasures stay
    on `record` until the older files are copied over and the collector has read those it has no record of. The steps are in
    runbook §8; with this release a scrub run under way can't undo its fresh start.
  - **GitHub's own checks are off (the owner's D-192: no paid minutes).** The last ran on 30 December; since then GitHub
    starts none ("your account is locked due to a billing issue"). Until they are back, all
    five run in yts's session before a change is offered: the tests on PostgreSQL 18 and through PgBouncer, the chart, the events,
    the secret scan, and the image with its scan.
  - **The official API only finds and reviews channels (the owner, 29 December, 20:35, in the master's chat; D-171):** "use the
    official api for getting new channels and reviewing the channels only and the channels that are approved by the review stays in
    the list and then the posts gets collected using our standard method not api, this way we avoid any possible issue with google".
    It ends D-170 of 20 minutes before (keeping views, likes and comment counts from the API), of which nothing was merged or
    switched on.
    - **Off, and to stay off:** the comparison of comment counts (`api.commentCounts`) and the daily look at every held video
      (`api.videoLooks`, D-168's step 2). Searches, the most-popular chart and the first look at channels go on.
    - **Taken out, merged (`469177d`; no migration, no schema or contract change):** what an API search or the chart showed of a
      channel already followed was stored as a video and read on the website. Now such a hit does nothing. Website and hashtag
      searches bring in uploads as before. Runbook §36.
    - **The review of new channels over the API, first step merged (`70c32fd`; compare; migration `0049`, an addition; no contract
      change):** about 1 unit a channel by calculation, so about 9,000 a day within the 9,500 units, where 4,800 are checked a day
      now. It decides by the same rules as the website's check. With `api.channelReview: compare` it reviews once the 3,000 channels that
      the check decided last; nothing follows from it, and two queries show how well the two agree. Off by default. New metric
      `yt_discovery_reviews`. Runbook §36. If they agree, a second step lets the review decide, with the website's check as the
      backup. It then frees about 600 website requests an hour, room for about 25 more channels.
    - **Deleted older videos, on the website instead (built; the master's yes, 29 December; no migration, no setting, no schema or
      contract change):** when a channel's own number of videos falls from one of its checks to the next, by 10 or more with the
      uploads in between counted, its lists are read on the website back to the oldest video yts holds (about 25 requests for 600
      held ones). The own check of each one that is missing comes at once and decides. So such a removal shows within about 6 hours
      in tier A, a day in B, 3 days in C and a week in D and M. Fewer than 10, and removals by a channel that uploads more than it
      removes, are noticed at the videos' own checks, as before: up to a week in tiers A, B and M, up to three months in C and D.
      New metric `yt_channel_lists_videos_total`. Runbook §37.
    - **Room without the API, by calculation:** about 600 more channels as it is, 680 with the lighter comment checks for tier B
      too, 700 with the review over the API, 800 with the lighter checks for tier C as well.
  - **70 IPs instead of 40 (the owner, 29 December: 20 of the 40 replaced with 50 new ones; being tested by the master).** What
    follows is by calculation, from the measured 46,300 requests an hour of 20 jobs and 51,250 of 24:
    - **The new IPs alone bring about a tenth more.** 24 jobs already make 96% of what 40 IPs can do. 70 IPs can make 93,333 an
      hour at 2 s each; 24 jobs fill about 60% of that, 30 about 75%, 36 about 90%. More than 24 is the owner's word (D-141).
    - **Proposed steps,** a day each: the new list with 24 jobs, then 30, then 36, with `scheduler.targetUse` 0.55, 0.7 and 0.85.
      The hourly plan counts IPs and not jobs, so at 0.9 it would plan for more than the jobs can do (corrected on 1 January,
      above). Back a step at more than 1 blocked request in 1,000 in an hour, late jobs, a slowed pool or waiting database
      connections.
    - **Room for channels:** about 390, 950 and 1,500 more at 25 requests an hour each; the cost is counted again on 1 January.
    - **Asked of the master:** how busy the 4 database connections are, and the worker's CPU and memory at 24 jobs.
  - **Noticing when a channel removes many videos at once (D-168, the owner's wish through the master, 29 December):** everything
    held about them stays. The master counts "many at once" in ClickHouse for all platforms; yts gives it the right date.
    - **Today:** every held video of a followed channel is checked at any age, but videos over 30 days old once a week to once in
      three months. So a channel's removal of many older videos looks spread over weeks.
    - **Step 1, merged (`d54b505`; the master's yes, 29 December; no migration, no schema or contract change):** a fault found on
      the way. A video that was gone, or whose comments were switched off, had all its comments marked deleted after two full
      re-reads, at 7 and 30 days. Now its comments stay as they are, its comment checks end, and a comment check that meets a page
      without a video brings the video's own check forward. New metric `yt_comment_checks_gone_total`. Runbook §37. No comment was
      marked wrongly yet (the master's count, 29 December, 13:47); 108 were one re-read away from it, and migration `0048` sets
      them back to no miss.
    - **Step 2, merged (`6f4582d`; the master's yes), switched off the same evening (D-171, above):** every held video looked at
      once a day over the official API's `videos.batchGetStats` (50 videos a unit, 10,000 units a day of its own), a day in
      compare mode first. The website still decides. New values `api.videoLooks` (off by default) and `api.videoLookUnitsPerDay`
      (9,500), new metrics `yt_api_video_looks_total`, `yt_api_video_looks_decided_total` and `yt_api_stats_units_*`, two
      alerts, migration `0047` (additions only). No event carries any of it. Runbook §37.
    - **Step 3 isn't needed (the master's count):** the website's own number of videos per channel is exact above 1,000 too, for 201
      of 202 channels. It also shows removals of videos yts never held.
    - **Instead, merged (`459099b`; the master's wish and yes):** yts now keeps the text of that number (`videos_text`), so `counts.posts` of
      `content.account` and `content.account_snapshot` says exact, or rounded for "1.2K videos", where it said "at least". Numbers
      read before stay "at least". Compare only exact ones: 1,225 followed by "1.2K videos" is no removal. A fall of 10 or more
      starts a look at the channel's lists (D-171, above). `yt.channel.v1` and `yt.channel_snapshot.v1` gain
      `videos_text`; new metric `yt_channel_videos_fell_total`; migration `0048`. Runbook §37.
    - **Open, the owner's own yes needed:** asking YouTube's player once for each video that is gone whether it was made private
      or removed.
  - **The first channels followed cost more than expected (the master's counts, 29 December, 18:10).** 66 channels with their past
    videos known, and 9 more that wait for theirs:

    | | Expected | Counted |
    |---|---|---|
    | Past videos of a channel, read once | about 100 | 627 |
    | Requests for each of them, with its comments | 4.4 | about 10 |
    | Uploads a day: mean, median, most | 2.2 | 7.1, 2.0, 71 |
    | Requests an hour for good, by calculation | 8 | 25 (a few very busy channels make the mean) |

    - **At that cost about 600 more channels fit, not 1,000.** The ranking starts with the biggest channels, so later ones should
      be quieter. Shorts have no date until they are read, so the real uploads a day are rather more.
    - **Why so many past videos:** the 45 days are about 60 in effect. YouTube writes "1 month ago" for everything from 30 to 59
      days, and yts takes that as 30. It stays so (the owner, 29 December, asked whether 30 days instead: "Keep about 60").
    - **Cheaper first loads (the owner, 30 December, in the master's chat):** "6000 is too much why is it so high? i think we can cut
      it down significantly". About 860 more channels of the owner's lists wait. Half of the 6,000 is a fixed cost of about 5 requests a
      video, also for one without comments; the other half is further comment pages and reply threads.
      - **Step 1, built (nothing lost, no setting):** the first check of a video's
        comments uses the page that the video's own reading has just opened, and an older video whose page shows no comment count is
        done at that page. By calculation about 5,000 instead of 6,000. Runbook §38.
      - **Step 2, built, off until its value is set (the master's yes, 30 December, as a technical change):** `worker.firstComments: 100`.
        For videos over 7 days old in tiers C, D and M first the newest 100 comments without replies; the rest later by a full
        re-read, marked partial until then. By calculation about 2,500 at once and about 3,000 later. Channels of tiers A and B and
        of clients stay as they are.
      - **Step 3, built, off, the master decides later:** `worker.firstLoadDays: 14` reads a new channel's videos over 14 days old in
        spare time: about 1,000 at once.
      - No migration, schema or contract change in any of them.
      - **The lasting cost decides as well:** at 25 requests an hour each, 860 channels need about 21,500. With 24 jobs about 390
        to 640 fit, with 30 about 950. The owner said yes to 30 jobs at once on 30 December, about 03:25, in the master's chat;
        `worker.workers` 30 and `scheduler.targetUse` 0.7 go live that night (the master's report).
    - **Following now pauses by itself when there is no room (live since about 18:55 on 29 December, `ae33354`; no migration, no
      schema or contract change):** while over 10,000 first readings of channels followed before wait, and after two hourly
      plans in a row that slow refreshes down, besides the 100 late jobs as before. `discovery.followPerDay` is then the most a
      day. New metric `yt_discovery_first_load_jobs`. Runbook §35. Two hours after it went live 27,180 first readings waited,
      30,201 at the start; it pauses until they are under 10,000.
  - **The first hours of `932a0a1` (the master's report, 29 December, 06:17):** the plan of 05:56 is right: 37,872 requests an hour
    needed of the 48,000 that 40 IPs may make at 90%, nothing slowed down, 41 IPs recommended (50 before the correction). Nothing
    late; 26 of 107,000 requests blocked in two hours (0.24 per 1,000). The first channel was followed at 06:12.
    - **The first evening (the master's counts, 29 December, 21:05):** 79 channels followed, 40 of them found and 39 from the owner's
      lists. 41,557 requests an hour needed of 48,000, nothing slowed down, nothing late; 26,395 first readings wait. 167 of 1.23
      million requests blocked in 24 hours (0.14 per 1,000). All 24 jobs busy, no restart.
    - **Waiting with 0.7 or more:** 170 of the owner's lists and 2,275 new finds. Between 0.5 and 0.7: 382 of the lists. At 75 a
      day the lists' 552 with 0.5 or more are all in around 5 January.
    - **To compare tier A with (24 hours to 02:38 on 29 December, without videos' first readings):** its checks found 24,491
      new comments and 6,841 new replies; tier B's 6,872 and 2,124.
    - **Next looks:** on 30 December in the morning tier A's lighter checks, then tier B's; on 2 January the real cost per
      channel and the disk, before more than 150 a day are followed.
  - **Room for more channels (the master's counts, 28 December, 21:03 to 21:12):** 1,218,963 requests in 24 hours, 95% of what 40
    IPs can make, 80 blocked (0.07 per 1,000), nothing late, no dead check. No older video waits for its reading. One tier A
    channel still has 4,208 older videos without comments, one tier B channel 3,895.
    - **30,065 channels are checked,** as free time went to the checks. In the ranking with 0.7 or more: 170 of the owner's lists
      and 1,454 new finds; with 0.5 or more: 552 and 5,075.
    - **The plan's sum was too high, and is corrected (the master's yes of 28 December; no migration, no schema or contract
      change).** It counted every refresh of a video, also those that a comment check's page stands for since `on`: 46,315
      requests an hour, where about 36,500 are needed. As soon as channels of tier C are followed, it would have slowed them
      down, in the end to 8 times less often. Now it leaves out what doesn't run. New value `scheduler.targetUse` (0.7 by
      default, 0.9 in production): how much of the IPs the plan may fill. The IPs it recommends are still counted at 70%.
      New metrics `yt_capacity_target_use` and `yt_capacity_pages_per_hour`. Runbook §7.
    - **100 new channels a day and more (the owner, 29 December, through the master, asked whether to follow 100 a day, half of
      them from the owner's lists):** "Yes and if more if possible then even better". The master started with 150 a day at
      06:12 on 29 December, 75 from the lists and 75 new finds from 0.7 on, once the corrected plan was right.
      After 4 days yts and the master look at the real cost, the disk and late work. Back to 0 when the plan slows channels in
      two hourly plans in a row, or more than 100 jobs are late for an hour. The limit is the total, not the pace: about 1,000
      more channels at 8 requests an hour each (the first ones cost about 25, see above).
    - **Lighter comment checks (the owner, 29 December, through the master): "yes, use the lighter comment checks".** A check
      stops at the video's page, 1 request instead of 3 or 4, when YouTube's comment count is that of the last full check. A
      full check still comes at least about once a day, once a week for videos over 7 days old. Always full: rounded counts,
      videos over 30 days old and the channels that clients watch. New value `worker.lightCommentChecks`, a list of tiers, empty
      by default; on for tier A since 06:12 on 29 December. New metric `yt_comment_checks_stopped_total`; no migration, no
      schema or contract change. What others can notice: a video's `synced_at` stays at the last full check, so it can be a day
      (a week) old, and a comment's new likes and edits come about once a day (a week). Neither the portal nor analysis reads
      `synced_at` today (the master, 29 December). Runbook §34.
      - **What it saves (from the master's counts of the 24 hours to 02:02 on 29 December, with 1,222,602 requests):** tier A
        made 101,000 checks that found the count unchanged or no comments. Up to 88,900 of them would stop, about 7,700 requests
        an hour or 15% of all; tier B up to 17,000 of 23,900, about 1,400 an hour.
      - **What would come later:** 100 of tier A's 101,000 such checks and 38 of tier B's 23,900 found something new.
      - **After three days: it works for tier A (the master's counts of the 24 hours to 1 January, 09:10).** 212,266 checks stopped
        at the page, about 440,000 requests less by the 2.1 a check of December. New comments didn't fall: 35,165 and 8,899
        replies, 24,491 and 6,841 before (the tier's channels are more now too). Of the 15,782 full checks under an unchanged
        count, 16 found something new (0.1%; the limit was 3%). 95 blocked of 1,743,609 requests, nothing late.
      - **Next, tier C instead of tier B:** B has 20 channels with 2 uploads a day left and 6 such checks a day. C has 636 channels
        and 31,091, of which 103 found something (0.3%). Only its videos' first two days can stop, 3 checks of 4; after that
        they are a day or a week apart and full anyway. That is at most about 38,000 requests a day (2%), by calculation.
    - **View counts (the master's last count, 29 December):** clearly lower than the one before in 0.75% of the pairs 15 to 45
      minutes apart and 0.09% of those further apart. As before; this is no longer counted.
  - **The first night of `41b97df` (the master's counts, 28 December, 08:12):** in 8 hours 407,618 requests (about 51,000 an hour),
    33 blocked (0.08 per 1,000), nothing late, no dead check.
    - **All of tier B's older videos are read:** 35,815 waited at 23:47, 1 at 08:12. Their comments are next: 28,743 comment jobs
      in 78 channels, 10,005 of them in one.
    - **One busy tier A channel still has 6,225 older videos without comments.** They fell by about 120 an hour in the night, so
      they take about two days more. Its new videos and refreshes come first, and it gets 3 jobs at once at most.
    - **The channel checks:** about 200 an hour, as set. The owner's two lists are loaded since 21:08 on 27 December (601 of list
      C, 1,620 found in November; none refused) and are checked first. Nothing new was followed until 06:12 on 29
      December.
    - **View counts after a day of `on`:** clearly lower than the one before in 0.71% of the pairs 15 to 45 minutes apart (0.86%
      before) and 0.06% of those further apart (0.04% before); 0.35% of all pairs, 0.44% before. So `on` makes them no worse,
      and it stays.
  - **The first full hour of `5c71cfa` (the master's counts, 27 December, 07:05):** 48,981 requests (43,937 two hours earlier), 7
    blocked (0.14 per 1,000), nothing late. The official API: 749 of 9,500 units used, none refused; 32,500 waiting channels had
    their first look, 30,268 still to come. Of the pages that comment checks opened, 7,202 of 7,916 stand for a video's reading;
    no errors.
    - **What `on` saves (the master's counts, 27 December, 20:00):** from 06:00 to 20:00 the videos' own refreshes fell from 193,424
      to 128,141 against the same hours of the day before, 34% fewer and lower in every hour: about 4,700 requests an hour, near
      10% of all. Two days are compared, so a part can have other causes. Comment jobs rose by 22%: the free room goes to
      older videos.
    - In the hour before 20:00: 3 of 48,799 requests blocked. The official API: 1,211 of 9,500 units that day, none refused. No
      rough date is left (the repair below).
    - **A fault in the check of new channels (found on 27 December; the master's yes to the fix; no migration, no schema or
      contract change).** When the About panel (the country) or the Videos tab couldn't be read, the check judged without it,
      and an Iraqi channel could be turned down for 90 days. Now such a check never turns a channel down and is tried again.
      **It had done no harm:** no channel had been turned down at all (the master's counts, 27 December, 20:23). Of that day's
      130 closed checks, 71 were channels already followed, and the other 59 were all accepted. Runbook §35.
    - About 6,075 channels with an estimate of 0.5 or more waited then, without the 80 that were followed already: about 30 hours
      of checks, after the owner's lists.
    - **Tier B's 177 backfills are done** (10:09 to 13:19 on 27 December), and tier A's too.
  - **The set-up is at its limit with tiers A and B (the master's counts of 26 December, 08:46 to 09:12):**
    - **All 20 jobs are busy:** 19.2 to 20.8 at once in every hour from 03:00 to 08:59, at about 46,300 requests an hour and
      0.2 blocks per 1,000. So nothing is stuck; there is no room left. Of the 08:00 hour's jobs in use, 13.0 were comment
      checks (5,864, 4.0 requests each), 2.8 videos, 1.8 searches and 1.0 pictures.
    - **P0 to P2 are on time;** P3 gets what is left. Older videos fell from 66,231 to 2,876 since 14:45 on 25 December, and
      their comments rose from 8,089 to 61,600 in tier A (13,724 in tier B). Of the 75,000 or so waiting comment jobs, 25,621
      are of videos that show no comment count and 38,233 of videos with 1 to 20 comments. Tier B's 177 backfills wait.
  - **None of the channels discovery found had been checked: 57,673 waited on 26 December (the master's count).** The check comes
    behind all older work of tiers A and B, so with those tiers on 40 exits it never got its turn. About 12,800 new ones come
    every day. Once that work was done, all would have been checked, and every accepted one followed at once.
    **Built (the owner's answer of 26 December, through the master: one overall ranking, not one per day, and the top of
    it):** a set number of checks a day runs ahead of older work; accepted channels wait in one ranking (channel score times
    relevance to Iraq); the best of the whole list are followed, a set number a day, in tier C at most. Following pauses by
    itself while other work is late. **All of it is off until the values `discovery.*` are set**; the release alone changes only
    that titles from the official API no longer count towards a decision. Migration `0043` adds columns to `candidates`,
    yts's own table; no contract change. Runbook §35.
    - **Merged on 26 December at about 15:40 Iraq time** ([PR 148](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/148)); live
      since 05:57 on 27 December, with 480 checks a day and nothing followed yet.
    - **The owner's own lists get at least half of the places (the owner's choice of 26 December, through the master).** List C's
      628 channels and November's 1,632 mention channels can go into the same ranking (`ytcollect channels import -ranked`)
      instead of being listed at once: best first, without a minimum, so that all of them are followed in the end. New finds get
      the rest (`discovery.ownerShare`, 0.5). Migration `0044`: a column on `channel_inputs` and three on `candidates`, yts's own
      tables. Tier B's 177 backfills come before all of it (done on 27 December).
    - **Suggested first values:** `ranked: true`, `checksPerDay: 480`, `followPerDay: 0`. After a day with the ranking looked
      at, 50 a day; 200 once `commentPageNumbers` is on with 24 jobs. Checks to 4,800 on the second day, then at most 20,000 (58,641 wait, 9,496 of them found three
      times or more, and 11,347 came in 24 hours).
    - **Merged on 26 December at about 15:58 Iraq time** ([PR 149](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/149)); live
      since 05:57 on 27 December. The two lists are in the ranking since 21:08 that day.
  - **The official API beside the website (the owner, 26 December: "Use it wherever it speeds things up, keep all the other
    methods, and keep the website as the backup", and later that day "You have it go ahead").** The approval's text isn't with
    yts's session; the owner told the master that it allows ranking channels and keeping data, with 10,000 units a day.
    - **Built first: a first look at every channel that waits for its check,** 50 for one unit. It only sets the order of the
      checks, so that the best come first; the check itself still reads the website and decides. When the units are used up or
      Google refuses, the checks go on in the order they have, with an alert. Values: `api.firstLook` (off), `api.unitsPerDay`
      (9,500). Migration `0045`: the table `api_units` and two columns on `candidates`; no contract change. Runbook §36.
      Merged on 26 December at about 16:52 Iraq time ([PR 150](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/150)); live and
      on since 05:57 on 27 December.
    - **Built second: comment counts over the API, compared only.** One unit gives the numbers of 50 videos. Comment checks make
      about half of all requests, and in 84% of those counted (tier A's videos under 3 days old) the count was the same as
      before. `api.commentCounts: compare` (off by default) reads the API's count before each check and counts whether it would
      have told what the check then finds. Every check still runs. About 3,000 units a day. Migration `0046`: the table
      `api_counts`; no contract change. Runbook §36. Merged on 26 December at about 17:02 Iraq time
      ([PR 151](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/151)); live since 05:57 on 27 December. In its first 65 minutes
      3,938 checks, all with the API's count in time; 129 had one from before to compare with: 122 the same, 7 changed.
    - **Then the owner's decision,** with a day or two of those figures: whether a check is left out when the API's count is the
      same. The master's wishes hold: never two in a row for more than a day on a video under 7 days, never on a rounded count
      (the API's are exact), never for channels that clients watch. On 29 December the owner chose the count on the video's page
      instead (lighter comment checks, above); the API's stays compared only.
  - **How many comment checks find nothing new is counted since 05:57 on 27 December (the master's yes, 26 December).** Tier A's
    videos under 3 days old already had such a count: in 35,680 of 42,324 checks in 24 hours (84%) YouTube's comment count was
    the same as before, and 79 of those found something new. A check that stops at the first page then would save about 3 of its 4
    requests. The new counters say it for every tier and age, with the requests and how late a comment would come. Nothing was
    skipped; the owner decided on 29 December (lighter comment checks, above). Migration `0041` adds one column to `comment_counts`,
    yts's own table; no contract or event change, no new setting, no extra request. Runbook §34.
  - **Dates: the exact ones are right, some first ones weren't (found by the portal, 26 December).** For 99.97% of 110,995
    videos the exact date and the date on the page are the same day. But for about 1 in 10 of the 32,725 videos whose first
    date was given to the day, that first date was wrong, by up to 172 days. The portal corrects a date when a more precise one
    comes, never the other way round.
    - **A cause found and fixed the same day (the master's yes for technical changes):** when a search, a hashtag page or the
      trending page found a video of a listed channel, yts called its date precise to the day, though YouTube had said only
      "3 weeks ago" or "1 year ago". Now the date goes out as precise as that text was, with the text. The same for the dates of
      the videos given as evidence in `discovery.candidate.v1`.
      **The master's counts confirm it:** of 13,820 videos that a search found and whose exact date is known, 12,037 were off by
      more than a day at first: up to 7 days where the list said weeks, 35 where it said months, 437 where it said years. Where
      it said hours or days, none was. Of the 13,024 wrong first dates, 13,015 came from searches and hashtag pages.
    - **And a vague date no longer stays:** when YouTube's player gives no exact date, the date on the video's page now replaces
      a less precise one. Before, the first estimate was kept. No migration, contract change or extra request. Runbook §25.
    - **899 videos still have such a rough date, marked precise to the day** (651 from the search, 248 from hashtag pages; all
      were read, and the player gave no exact date). Migration `0042` marks them as rough as they are and brings their next
      reading forward, spread over the half day after the restart of 05:57 on 27 December: about 2 requests each, 1,800 together. The page's date, or
      the player's exact one, then takes its place. The migration changes no date and deletes nothing. It does the same for
      videos first found through the official API (not counted yet), so that the API's date doesn't stay.
    - **What the portal must know:** where the player still gives no exact date, the right date comes marked "to the day", like
      the wrong one it replaces. "More precise replaces less precise" alone would keep the wrong one.
  - **The first full hour of `ea7e313`** (17:53 to 18:53 on 25 December, the master's counts): 18,398 video and 3,738 comment
    jobs, nothing refused, the pool's speed at 1, and nothing overdue at P0 to P2 except 9 jobs on three busy channels. The
    hour from 18:00 had 42,004 requests when it was counted at about 18:53, the most so far.
    - **Older work (P3) falls, but its job count hides it:** each older video that is read adds a comment job. Videos went from
      65,381 to 54,327 and comments from 22,146 to 32,272. In time per job (24 December: 1.6 s a video, 6.1 s a comment job),
      about 183 hours of one job's work are left, 6.5 fewer than an hour before: about 28 hours at that pace.
    - **Tier B's 177 backfills have still not run,** so its older videos aren't in that count. They come after tier A's.
    - **Do 40 exits carry tiers A and B?** Only just, without room to catch up after a bad hour (yts's estimate at 20:00 on
      25 December; it replaces the 34,000 to 42,000 for tier A given here at 19:00). The master counted 1,383 uploads in 24
      hours in tier A and 922 in tier B. At the requests per job measured on 24 December (a video 1.06, a comment check 3.26, a
      full re-read 10.1), a video costs about 540 requests in its first 30 days in tier A and 230 in tier B.

      | Requests an hour, once the older videos are in the rechecks | As it is | With one page for both (below) |
      |---|---|---|
      | Tier A | 30,900 | 25,400 |
      | Tier B | 8,700 | 7,200 |
      | Feeds, tabs, posts, searches, candidates | 1,800 | 1,800 |
      | Pictures at 60 a minute | 3,600 | 3,600 |
      | Together | 45,000 | 38,000 |
      | Exits at the planner's 70% | 48 | 41 |
      | Jobs busy, of the 19 for videos and comments | 19 | 16 |

      40 exits make 37,333 at 70% and 53,333 at the very most. Tier C adds about 3 exits for each upload a day per channel. The
      weekly and monthly rechecks of videos up to a year old add 7 to 9 exits over the coming year.
    - **One page for both. The owner, 26 December: "Yes, build it: take a video's numbers from the page the comment check
      already opens, in compare mode first."** A comment check opens the video's page first, and that page has the views, likes
      and comment count a video reading asks for again. Built: `worker.commentPageNumbers`, `compare` in the production values
      (`off` by default). It counts how the page's numbers compare with the video's last reading, by type of video, and changes
      nothing. When a day of counts agrees, the master sets it to `on`: the page is then stored as a reading, and the video's
      own one is skipped. Where a number is missing or rounded, the separate reading stays. It saves up to 7,100 requests an
      hour. With `on`, a reading can come up to a tenth of its interval later (3 minutes of 30), to fall together with the
      comment check. No schema or contract change, and the events look the same. Runbook §32.
      - **Live in `compare` since about 04:28 on 26 December, with `36f99d7`.** That version often compared a new video's page with
        the numbers of its channel's feed, which can lag, and not with the video's own reading. Fixed with `7b9a189`; the full
        day of counts started at 05:26. In its first 5 minutes about 730 of 755 pages could have saved a request.
      - **The full day (to 05:35 on 27 December): the numbers agree, so it is `on` since 05:57.** Within 2 minutes of the video's own
        reading, likes and comment counts never differed by more than 2% (or 5); views did in 99 of 4,216 cases (2.3%), more than the 1
        in 100 set before. That is no fault in reading: both send the same request and read it with the same code, and a video's
        own readings go down in the same way without it (686 of 80,205 pairs 15 to 45 minutes apart). So a view count can be a
        little lower than the one before, as until now. The master counts that again after a day.
      - **Videos without comments count too (the master's yes, 26 December).** YouTube shows no comment count on them: 6,551 of the
        17,806 videos checked in 24 hours. The video's own reading finds none either, so it is skipped for them as well, unless
        yts holds a comment of the video or a reading once showed a count. Counted apart as `no_count_either`.
    - **Jobs at once (`worker.workers`):** 24 since 05:57 on 27 December (the owner's yes, through the master), 20 before. Back to
      10 if more than 1 request in 1,000 is blocked.
    - No other chart setting lowers tiers A and B: the planner slows only C, D and M.
  - **Videos about Iraq only by their tags kept losing that mark (fixed on 26 December, the master's yes; no schema or
    contract change, no extra request).** Tags come only with a video's first reading, and each later reading matched without
    them. Now a reading matches on what is stored. The lost marks come back at each video's next reading. Live since about
    04:28; 7,097 videos had lost it (the master's count at 04:33). A day later 89 are left: 83 come back within 8 days, and 6 are
    removed from YouTube. Runbook §33. It
    touches mostly the channels collected in full, where only the mark and the matched keywords were missing: the numbers and
    comments went on. In channels collected only for what matches, a new upload is opened only when its title or description
    matches or a search finds it, so one that matches only by its tags is mostly never collected there. That is as before.
  - **Everything ran at 10–20% from about 15:15 to 17:11 on 25 December:** a few commenters' pictures that YouTube refuses to
    every address fed the pool brake (the counters at first: 5 image requests blocked, 0 got through on another address).
    The pictures were paused from 17:11 (`worker.avatarWorkers: "0"`, the owner's yes in the master's session), which brought
    the pool's speed back to 1, until the picture fix below went live at 17:50. Nothing was lost; the work ran late.
  - **The picture fix (the owner's yes, 25 December: "refused pictures are set aside, they never slow down videos and comments,
    and pictures come at 60 a minute"; no schema or contract change).** Images' refusals no longer feed the brake or the
    quarantine. A picture that three addresses were refused is tried again after a day, then a week, then given up until it
    changes. Images come at most at 60 a minute over all addresses (`worker.imagesPerMinute`), and stop by themselves for an
    hour after several refusals. At 60 a minute the 395,000 waiting ones take about 4.6 days and 7% of the addresses. One job
    does that, so `worker.avatarWorkers` is 1 in the production values (3 before). Runbook §7.
  - **Loaded:** the channel lists of tiers A (80) and B (177). At 13:10 on 25 December: 140,650 videos of 257 channels and
    691,392 comments; no dead jobs, about 0.1 blocks per 1,000 requests.
  - **Tier C's list and November's mention channels** are in the ranking since 27 December (above) and not followed yet. Tier D
    isn't loaded.
  - **The queue on 25 December is real work:** tier A had 66,233 older videos waiting (38,033 ordinary videos, 24,742 Shorts,
    3,458 streams), and none of tier B's 177 backfills had run. Only 36 of those Shorts are certainly outside the 45 days. The
    limit was the ten jobs at once.
  - **Shorts fix (the owner's yes, 25 December; no schema or contract change):** the Shorts tab has no dates, so the backfill
    asks the player for one per page. When the player gave none (resting after a block, an error, no date in the answer), the
    list was read to its end, up to 400 pages, without a word in the log. Now the watch page's date line is read instead. When
    that gives none either, the list stops there, what was found is kept and queued, and the backfill runs again later. A Short
    read without the player gets that date too, give or take a day, instead of counting as new at every reading. Runbook §7.
  - **Ten jobs at once make about 17,000 requests an hour,** about a third of what the 40 exits can do (from the pod's CPU, and
    from November's 12,325 with 7 jobs running). The earlier estimate in `master/yts-ips-discovery-media.md`, 30,000 to 36,000,
    was too high.
  - **Commenters' pictures:** 395,602 waiting and 8,325 stored at 15:39 on 25 December. **The owner, 25 December: "Yes, use 3 of
    the 20 workers for commenters' pictures."** Built: `worker.avatarWorkers` jobs download them first, and take other work when
    none is waiting. Migration `0039` adds one index on `schedule` and nothing else. Runbook §7. The pace of 60 a minute
    (above) came the same day.
  - **Before C and D:** in `ytcollect health`, nothing overdue at P0 to P2, tier B's 177 backfills done, and the P3 work of
    `video`, `comments` and `post_comments` falling. Count that work in time, not in jobs: (videos x 7.7 + comments x 6.1 +
    post_comments x 2.4) / 3,600 = hours of one job, where 7.7 is a video with the comment job it adds. Leave `media` out: those
    are held thumbnails, which go away for a week without being read. Then 100 typical ones of tier C's 628
    channels first, and the rest after a day's count of their uploads (settled with the master on 25 December).
  - **The two busiest channels couldn't catch up:** each channel ran one job at a time, and on 24 December that one job was
    busy 81% and 63% of the day on them (171 and 162 uploads a day). At about 15:00 on 25 December they held all of tier A's
    overdue P0 to P2 (1,484) and 24,279 P3 jobs. **The owner, 25 December: "yes to up to 3 jobs at once for one channel."** Built:
    `worker.channelJobs` (3 in the production values, 1 by default); two jobs never work on the same video, post or page. The
    total of jobs and the pacing are unchanged. Migration `0040` adds one small index on `schedule` and nothing else; with it,
    taking a job no longer reads the whole queue (12 ms instead of about 100 ms on a test copy of production's size).
    Commenters are now stored in one fixed order, so two jobs that store the same people never block each other. Runbook §7.
    - **After two hours:** their new videos and comments are on time (8 jobs overdue at P0 to P2 at 18:53). Their older work
      started moving at about 19:50: 21,931 videos at 19:51 and 21,380 at 20:03, about 2,750 an hour. Three jobs are enough for
      them: once caught up they keep about 1.9 and 1.8 busy.
  - **Never a second worker:** each paces every exit by itself, and the chart refuses it. The exits are shared with three
    other services, so watch their blocks too when `worker.workers` goes up.
- **Paused from 15 November to 23 December** while the platform was rebuilt.
- **The owner's decisions of 20 December**, given to the master:
  - (b) "Show the names and all information of all accounts/pages not just codes", replacing the writer-hidden and
    pseudonym rule. yts's events already carried commenters' real IDs, handles, names and pictures; PR 1 adds their
    verification to the reference and stops exports replacing authors with keyed hashes (a hash is only added beside
    them on request). Erasure is unchanged by (b); D-098 changed it later (below).
  - (a) "Lets make the discovery more complete by doing all your suggestions" and "All types of discovery should always
    be on". Planned as PRs 2–8: cross-platform hand-offs, the channel network, hashtag and variant search, trending in
    Iraq, an Iraq filter into the candidates' relevance, a channel score, and every route on in production.

- **Collection stopped from 9 November 19:30 to 11 November 00:09 Iraq time** (16:30Z to 21:09Z). The cause was yts's own
  quarantine rule: one block of any kind on 3 different UTC days within a week set an IP aside for good. The pilot ran across
  7, 8 and 9 November, so its 47 player blocks in about 393,000 requests took all 10 IPs. The exits themselves were fine.
  The master restarted the worker at 21:09Z on 10 November, which cleared it.
- **Live since 14 November, about 05:33 Iraq time (02:33Z): `beb6636`** (the scheduler keeps its tasks' last runs), on
  40 exits; `3ce6d20` (incident switches, lighter commenter graph) is being deployed in platform PR 169 with three daily
  tasks paused. Before them: `cb85201` from 04:56 Iraq time (01:56Z, platform PR 164, suggested videos in discovery).
  Before it: `f23914d` from 03:34 Iraq time (00:34Z, platform PR 158), the first on 40 exits, after `7b6c997`
  (the player-length fill rate, PR 155). Before them: **`8762275` from 13 November, 19:03 Iraq time** (platform PR 148), on the
  10 IPs, with two overrides until
  the new IPs come: `worker.workers=10` and `worker.mediaHold={thumb,author_avatar}`. So on 10 IPs it adds Facebook discovery
  (off until the collector's address and key exist), post images (spare time) and migrations 0020–0021. Listed channels'
  new or changed avatars and banners run at P2 (a few a day). The master's go-live check passed 8 of 9 lines; "media
  acknowledged" waits for thumbnails, which are held. Before it: `6dfa4c7` from 12 November 01:05Z, the thumbnail hold
  (D-052: "Not now for thumbnails"); `624de33` from 11 November 11:17Z, the owner's
  queue order (D-052, below), `d0b93cd` from 07:32Z (nameless channels as partial accounts), `34ff031` from 06:54Z (health
  by tier) and `f87e02e` from 05:46Z (Go 1.27.4).
- **The owner's decision of 13 November (D-060): from 10 to 44 IPs.** 34 new exits go after the 10 in the proxy list,
  shared with Instagram and TikTok as the 10 are. A worker restart picks them up. What to change and what to read is in
  [`master/yts-ips-discovery-media.md`](master/yts-ips-discovery-media.md), which also answers the owner's questions on
  discovery and media, and the client's on count readings and comment picking (CLIENT-REQ-020). Built for the same
  restart, with the master's yes: 30 jobs at once instead of 10 (`worker.workers: 30`), and commenters' avatars held
  (`worker.mediaHold: [author_avatar]`) until the owner decides.
- **The owner's decision of 13 November (D-061): "youtube thumbnails turned on"**, replacing D-052's hold; of avatars
  and banners, "yes i need them" (listed channels only). The thumbnail hold is lifted in the production values. Images
  still run only in spare time, so none download while the 10 IPs are full. **Built with the master's yes** ("that is how
  'youtube thumbnails turned on' is meant to work"): a new video's first thumbnail at P1, with its channel so tiers A and B
  go first; a backfilled video's at P3; the recheck a week on at P3; a listed channel's new or changed avatar or banner at
  P2; older images in spare time. With 44 IPs that is about 1,400 requests an hour at P1, 3–4% of the IPs; a thumbnail
  arrives within about an hour of the video's first reading.
- **The owner's decision of 13 November (D-065): "activate Facebook discovery".** Built: the scheduler sends the Facebook
  links on listed channels' About panels and descriptions to the Facebook collector, each once, at most 200 a day; off
  until the master sets the address and the key's Secret (`scheduler.fbDiscovery`). No request to YouTube. Runbook §19.
- **40 exits since 14 November, 03:34 Iraq time.** On 13 November the owner said "for the time being keep running things
  and make sure its all smooth"; on 14 November the proxy list was replaced with 40 exits (`yt_proxies_total` 40). The
  two overrides (`worker.workers=10`, `worker.mediaHold={thumb,author_avatar}`) stay until PostgreSQL has at least
  100 GB free; they go together.
- **The capacity plan counts 40 exits again** (fixed by `beb6636`, PR 105). After each restart the scheduler had re-run
  its daily tasks before the hourly plan, so the plan stayed at 10 exits after the move to 40 (the worst monitor gap was
  28 minutes). Since `beb6636` the scheduler keeps each task's last run across restarts and runs due tasks with the
  shortest period first. Its first plan, at about 05:33 Iraq time, counted 37,333 requests an hour; the stretch then
  came down to 5.33 and keeps falling by up to 1.5 times an hour. New alert: CapacityPlanStale (plan over 2 hours old).
- **Incident, 14 November from about 05:20 Iraq time (02:20Z): the shared PostgreSQL restarted** (about 02:37Z and
  02:51Z), and pods of all four collectors were unready. The cause isn't known yet: only the owner's DigitalOcean console
  shows PostgreSQL's log. The master's prime suspect is tks's catch-up job, so the master stopped tks's scheduler.
  Data on disk is 45.1 GB of 200 GB (yts 6.8 GB), so disk space for data isn't the cause. yts's part:
  - three deploys in two hours each re-ran yts's daily tasks; the heaviest, the commenter graph, rewrote its whole
    table (0.21 GB) each time. Since `beb6636` deploys no longer re-run them.
  - `3ce6d20` (PR 106) adds incident switches: `scheduler.pauseTasks` and `scheduler.replicas: 0` (runbook §7). It also
    makes the commenter graph write only changed pairs. The master is deploying it with the commenter graph, privacy
    audit and enrichment order paused until PostgreSQL is stable.
- **The owner's rule of 14 November (D-076), option 2:** "a foreign channel is collected in full once at least 10% of its
  recent videos relate to Iraq; below that it stays as now: its Iraq-related videos are still collected, but not its whole
  channel". Built (PR 109): admitted channels are core at 10% (was 30%); mention channels discovery admitted move to core
  when their feed reaches 10%, at no extra request. On 14 November there were 1,631 mention channels from discovery and
  1,267 core channels (307 listed by the owner, 960 by discovery). Runbook §21.
- **For the owner (not urgent): how long sent events stay in the outbox.** The outbox is yts's biggest table, 4.6 GB
  of yts's 6.8 GB on 14 November. It holds events the relay has already sent to Kafka (nothing is waiting): the owner
  set 7 days for them on 7 November, and the relay has run since then, so it levels off from 14 November at 7 days'
  worth. With 40 exits that would be about 17–33 GB. A new chart value, `scheduler.outboxKeep` (default `168h`, the 7
  days), lets the owner choose: 48 hours would keep it at about 5–9 GB, 24 hours at about 2.5–5 GB. Kafka keeps the
  events; the copy in the outbox only serves a replay. yts suggests 48 hours. (Corrected the same morning: an earlier
  note here said the relay was off; it has been on since 7 November.)
- **The owner, 14 November: "add the suggested videos to the discovery as well".** Built: channels of suggested videos
  whose titles match the Iraq keywords become discovery candidates, at most 500 a day. Runbook §20.
- **40 exits:** the owner's new list, two logins per port; still with `worker.workers=10` and
  `worker.mediaHold={thumb,author_avatar}` until the database shows 100 GB free.
- **Community post images (fix 21) are built**, under the owner's "all platforms media" (the master's yes, 13 November).
  One request per image, in spare time like other images. Poll options and the linked video are still to do.
- **Waiting:** from the master, ClickHouse bytes per yt event and PostgreSQL CPU and IOPS, to add analysis storage and
  database load to [`master/yts-coverage-sizing.md`](master/yts-coverage-sizing.md).
- **11 November:**
  - **tiers A and B were falling behind, and feed checks ran hours late in every tier** (health at 06:54Z and 07:56Z): priority
    2 (feed checks and refreshes) got almost no time, and priority 3 none, because priorities 0 and 1 took it all. The cause was
    in the code: a job kept the priority it was first queued with, so every later reading of a video first found as new
    stayed at priority 0, and its comment rechecks at 1. [`master/yts-queue-order.md`](master/yts-queue-order.md) has the
    analysis. **The owner approved all three fixes (D-052), and they are built:**
    - Fix 1 (PR 89): feed and tab checks at priority 0.
    - Fix 2 (PR 90): tiers A and B first within a priority.
    - Fix 3 (PR 91): a video's later readings, and comment checks once the video or post is two days old, at priority 2.

    **Live since 11:17Z (`624de33`).** At 12:23Z all three were doing what they should:
    - Feed and tab checks were all on time (0 due), so new uploads are found at the set intervals again.
    - P0 held only 8 new videos, and the rest of the video jobs were P2 refreshes (50,071). P1 comment scans fell from
      12,745 to 4,257.
    - Within P2, tier A and B video refreshes were at most an hour late, against tier C's 5h42m.

    Still to come: P2's oldest work (tiers C, D and M and searches, 11 hours late) and tiers A and B's P3 backlog (older
    videos' comments). The next readings show whether P2 catches up. The P3 backlog also needs the IP decision.

    **By 14:20Z the 10 IPs were full.** They made 12,325 requests an hour, and the busiest hour reached 96% of what 10
    IPs can make. That is not the 10-jobs-at-once limit: only 7 jobs were running.
    - New uploads were found in 25 minutes at the median and 90 at the 90th percentile.
    - No job failed, and there were 0.2 blocks per 1,000 requests.
    - Tier A stayed on time.
    - Tier B fell behind by about an hour each hour. Tiers C, D and M, older videos' comments, images and commenter
      profiles don't keep up.

    About 16–18 IPs keep everything running at today's slowing, and about 20 also clear the backlog. The owner decides
    after the 24-hour capacity plan tonight. The database grows about 1.3 GB a day at this pace.

    **The 24-hour plan (to 03:00 Iraq time on 12 November)** confirmed it:
    - 286,733 requests a day, with 0 failed jobs and 0.3 blocks per 1,000 requests;
    - 198,446 new comments;
    - work that is never slowed comes to 9,733 requests an hour, already above the 9,333 the planner allows for 10 IPs.

    For today's list:
    - 17 IPs run everything at today's slowing;
    - about 30 also run commenter profiles and images, which are the main route to the channels Iraqi audiences interact
      with, and clear the backlog;
    - 62 run everything at the set intervals.

    The owner's coverage target (D-054: every Iraqi channel, plus those Iraqi audiences engage with) is sized in
    [`master/yts-coverage-sizing.md`](master/yts-coverage-sizing.md). It estimates about 30,000 channels (low) to
    150,000 (high), all estimates. At today's slowing, with profiles and images, that needs 83–178 and 321–686 IPs.
  - **3 channel events refused** by the contract checks since about 85 hours ago (retried at each relay restart): each
    channel's page gave neither a title nor a handle, and an account needs one or the other. Fixed (PR 87, live since
    07:32Z): such a channel goes out as a partial account (what is known; consumers keep the name they have), and its page
    is kept as a parse failure. The 3 went out, nothing is refused, and `OutboxRefused` cleared.
- **The owner's decisions of 11 November** (live since `cf43f57`; deployed 10 Nov 22:48Z at `519c220`, then `834ea64` and
  `cf43f57`):
  - **the quarantine fix:** only 3 or more page blocks a day count, on 3 days in a row. Quarantines are saved and lifted
    with `ytcollect proxies release`. A database-backed alert fires if every IP is out, and the worker waits instead of
    failing jobs. Since the deploy: no page blocks, a few player blocks at each restart, nothing quarantined.
  - **the slower refresh:** the capacity planner fits the work to the 10 IPs at 70% busy. It refreshes tiers C, D and M less
    often (up to 8 times), never A and B, and never new-upload detection. Images and commenter enrichment run only in spare
    time.
  - **avatars and banners:** handed off to analysis and deleted; the hand-off is on. Thumbnails were held from 12 November
    (D-052, "Not now for thumbnails"). **The owner released them on 13 November (D-061): "youtube thumbnails turned on"**;
    of avatars and banners: "yes i need them". `worker.mediaHold` is now empty.
    Images run only in spare time, so none have run yet.
  - **the report's IP counts:** they now allow for each answer's time.
- **Capacity, first plans after the deploy** (supply 9,333 requests an hour):
  - the work that is never slowed is already about 10,800 an hour, and the stretch is climbing to its cap of 8;
  - comment scans are about 80% of the demand (video comments 16,312 an hour, post comments 6,417), because most videos
    are under a week old and on the frequent rungs;
  - there is no spare time yet, so images (and the hand-off to analysis) and commenter enrichment wait. Part of the
    demand is the backlog of the 28-hour stop.

  The plan 24 hours on (about 23:56Z on 11 November) gives the steady figure. Then the owner decides between more IPs and
  scanning young videos' comments less often.
- **Built and merged:** every production step of the plan (1–20). That is the collector, comments, posts and playlists, discovery,
  capacity planning, privacy tools (dormant), images, the archive, webhooks, and the Docker Compose deployment, all with tests. See
  [plan.md](plan.md) §10.
- **The 48-hour pilot (fix 11) ran** from 18:29 Iraq time on 7 November, run by the master's ops workflow. Its IPs went into
  quarantine one by one on 9 November UTC, the last at 16:30Z, an hour after its window ended (above). The report will show
  how much its last day lost. The proxies are
  igs's 10 US ISP IPs, shared until yts's own are bought (the owner, D-042). It uses a 2 s gap per IP, 10 jobs at once and a 7-day
  backfill. The 46 Iraq place names are loaded, and the owner's 329 channels were imported at 18:52. An hour later, 374 channels
  were listed (45 more found by discovery), 5 of the owner's inputs were unresolved, and no jobs were failing or dead. The first
  day goes to the new videos and their comments (the top priorities); the rest drains after. The report covers 18:29 on
  7 November to 18:29 on 9 November: [`master/yts-pilot-report.md`](master/yts-pilot-report.md). In short: it works, comment
  sections were complete and YouTube barely pushed back, but the 10 IPs were full. The list grew to 2,646 channels, which need
  at least 19 IPs; the lowest-priority work (backfill, enrichment, images) never got a turn.
- **Deployed to production (7 November, the master):** on the platform's cluster through Argo CD, at `9a4700d`, then pinned to
  `145e68c` (no overrides left but the image and the worker count). The migrations ran (PreSync hook) and the scheduler is
  running and ready. The worker was held at 0 until the pilot (above) started, on igs's shared IPs until yts's own are bought.
  Push stays off. The two fixes the deploy needed are merged: the London VPC (`10.30.0.0/16`, ports 5432 and 25073) and the
  registry's pull secret in `values-production.yaml`.
- **The relay is live** (the master, 20:24Z on 7 November): `yts-relay` running since 20:17Z, canary checks on, the media hand-off
  off until the owner decides. Kafka granted the transactional ID `yts-relay`, so batches go in transactions. In its first 8
  minutes the platform's writer took 273,387 yt events into ClickHouse (posts, comments, metrics, accounts, media, discovery
  candidates, coverage) with 0 dead letters and no insert errors. Should Kafka ever refuse the transactional ID,
  `relay.transactions: false` sends without transactions (runbook §16).
- **Phase 0:** has ended (the owner, 6 November). The census of 5 November was not run: there are no new long runs on the shared
  server (D-026). The final numbers come from the 4 November report and the 5 November discovery, into `docs/phase0-results.md`.
- **Now building:** the owner's fix list (REQ-010) and the contract adoption (REQ-021), approved on 6 November. Progress, one row per
  fix: [`master/yts-fixes.md`](master/yts-fixes.md).
  - **Done:** every fix before the pilot: 1 to 10, 13 (non-root image), 14 (Helm chart), 16 (pinned bases, image scan, releases)
    and 17 (database TLS and roles), plus the proxy `country=` tag and PostgreSQL 18; and fix 12 (below).
  - **Fix 12, the outbox and relay, is done:** all 7 PRs merged on 7 November, as planned in
    [`master/yts-contract-adoption.md`](master/yts-contract-adoption.md). The owner answered on 7 November: sent outbox rows go
    after 7 days, and the code generator may run here. **PR 1, the outbox, is merged**
    ([#60](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/60)): every write adds its events in the same
    transaction as the data; no Kafka yet. **PR 2, the contract mapping, is merged** ([#61](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/61)): every event becomes a contract v1.2.0
    message checked by the contract's conformance package; `ytcollect outbox check` runs the checks on real events. **PR 3,
    the `yt.*` messages, is merged** ([#62](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/62)): the platform events with every field yts holds, generated with buf, checked in CI. **PR 4, the relay, is
    merged** ([#63](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/63)): `ytcollect relay` sends the outbox to Kafka, both message sets in one transaction. **PR 5, the relay in the
    chart, is merged** ([#64](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/64)): off until Kafka is there; `relay.enabled=true` turns it on. **PR 6, discovery candidates
    and hourly coverage, is merged** ([#65](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/65)); it also stops a video first seen through the official API from going out before its
    website read. **PR 7, the media hand-off, is merged**
    ([#66](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/66)): thumbnails are announced to analysis, and each file is deleted once
    analysis acknowledges it, or at its 72-hour deadline; the record stays. It runs in the relay; the
    master keeps it off until the owner decides, so every image is kept.
  - **REQ-023 and REQ-024 (the owner, 7 November): done**, merged in
    [#68](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/68) (merge commit `7f9677ca5fe853160821b2b9226f6e4deea4396c`,
    sent to the master on 7 November with the test method and the idle numbers). yts now fits the platform's PostgreSQL behind PgBouncer in
    transaction mode: no session locks (the relay holds a lease row; the migrations and new partitions use locks that end with
    their transaction), no statements prepared on the server, no startup parameters, at most 4 connections per process, and a
    wait for a free connection when the database is full (45 minutes for the migrations). While idle it touches the database far
    less: readiness checked at most once a minute, liveness without the database, polling that backs off to every 30 seconds.
    Idle queries per minute through PgBouncer, before and after: worker 60 → 12, scheduler 45 → 36 (one burst a minute, the
    gauges), relay 67 → 16 (12 of them the lease renewal every 5 seconds the platform asks for). The test suite runs through
    PgBouncer in transaction mode with prepared statements off, here and in CI.
  - **Next:** the pilot report (fix 11) after 18:29 on 9 November. The relay sends the outbox as it fills (above).
- **Legal sign-off:** received (D29). Comments and all their public data are collected.

## Approved by the owner (11 November): the quarantine rule

What stays the same: the 2 s pace, the rests after a block (30 min, 2 h, 12 h, 24 h), trying another IP after a block, parking a
request blocked on 3 IPs, the pool brake and the WEB client.

What changes:

1. **A day counts towards quarantine only if it was a bad day:** at least 3 blocks on page requests that day (player blocks don't
   count, as they already don't for the brake and for the healthy-IP count), and on 3 days in a row, as the plan says.
2. **A quarantine is saved and restored at start,** so a restart no longer undoes one, and a command lifts it
   (`ytcollect proxies release`).
3. **An alert for "every IP quarantined" from the database.** It works even when the worker isn't Ready or isn't scraped.
4. **The worker stops taking jobs while no IP is usable,** instead of failing each one and pushing it hours back.

The block counts the master read (47, all on the player, in about 393,000 requests) show the pace and the exits are fine.

**Decided (the owner, 11 November, through the master): refresh channels less often for now; more proxies come later.** Done
in the capacity planner: it now fits the work to the 10 IPs at 70% busy and refreshes tiers C, D and M less often as needed,
never A and B and never new-upload detection (runbook §7).

## Ready for the pilot (fix 11)

yts's side is ready on `main` at `edab872` (6 November):

| Item | Value |
|---|---|
| Chart | `deploy/helm/yts`, values `deploy/helm/yts/values-production.yaml` ([README](../deploy/helm/yts/README.md)) |
| Image | Built from the repository's `Dockerfile` (bases pinned by digest) with `--build-arg VERSION=<tag> --build-arg REVISION=<commit>`, or published by pushing a `v*` tag (`ghcr.io/<owner>/yts:<tag>`) |
| Helm image keys | `image.repository`, and `image.digest` (preferred) or `image.tag` |
| Secrets it mounts | `platform-credentials` (`POSTGRES_*`), `proxies` (`proxies.yaml`), `yts` (`privacy_key`, made by the owner from the README) |
| Pilot settings | One worker, 2 s per proxy IP, 10 jobs at once, a 7-day backfill; the cost report with `ytcollect report` |

**Still needed before it starts:** the cluster and namespace; the proxies (bought, and in the `proxies` secret); the owner's `yts`
secret. The owner starts and stops the pilot; I give the commands, one per step, and write `docs/master/yts-pilot-report.md`.

## What runs where

| Where | What | Since |
|---|---|---|
| Shared pilot server (`201.79.36.209`) | `ytprobe-detect` (Phase 0 new-upload detection, RSS every 15 minutes for 327 channels). No memory limit. **To be stopped by the owner** (its data files are kept) | 2 November; restarted 4 November |
| Shared pilot server | Owner-run `ytprobe` jobs (`discover`, `census`), about an hour in total | Last run 5 November |
| Proxies | The 10 ISP IPs of fbs's pilot, shared with fbs | 2 November |
| Anything else | Nothing | |

## Decisions (owner, 6 November)

1. **Production and the 48-hour pilot run on the platform's Kubernetes cluster** (D-012, D-026), once the owner confirms it is
   ready. Nothing is bought for yts; no new long runs on the shared server.
2. **Order:** fixes 13, 14, 16 and 17 (non-root image, Helm chart, releases, Postgres TLS) come before the pilot. The pilot began
   without Kafka; the relay joined it at 23:17 Iraq time on 7 November. Discovery runs during it at low priority.
3. **Proxies:** the owner confirms with the purchase whether yts gets its own IPs, with a country for each.
4. **Media for analysis:** thumbnails and community-post images, kept until analysed. No audio, video or transcripts.
5. **The contract v1.0.0 is published** (D-016). The `content.*` mapping follows the outbox (fix 12).

**Answered by the master (6 November):**
- the database `yts`, with the roles `yts`, `yts_app` and `yts_ro`;
- credentials arrive as files from the secret `platform-credentials`;
- proxies arrive in the secret `proxies`, key `proxies.yaml`, one line per proxy with `country=`;
- raw responses go under `yts/keep/` and `yts/30d/` in the raw bucket. The platform expires `yts/30d/`; yts never deletes.

**Answered by the master (6 November, fixes 14 and 17):**
- `platform-credentials` carries `POSTGRES_CA_CERT` (the PEM): yts now verifies the server (`verify-full`).
- `POSTGRES_USER` owns the `yts` database and its `public` schema; `migrate` grants `yts_app` and `yts_ro`.
- Object storage comes from the same secret (`S3_ENDPOINT`, `S3_REGION`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_BUCKET_RAW`,
  `S3_BUCKET_MEDIA`): the chart now reads them, and storage is on in the production values.
- The contract is at v1.2.0 (additions and checks only). The master wants, when REQ-010 is done: the commit, the image details,
  the chart path and values file, the Helm image keys, and the outbox topics with their retention.

- Network: the managed services sit in the production VPC (`10.30.0.0/16`, London since 7 November: D-030) on PgBouncer's 5432 and Kafka's 25073; the schema registry in
  namespace `platform`; HTTPS anywhere; the proxy exits once bought. The chart's network policy now follows this.
- Prometheus picks up every ServiceMonitor and PrometheusRule; no labels needed. Alerts go to the owner's Telegram.

**Still open with the platform:** the proxy exits' addresses, once they are bought.

**Changes to report (additions only):**
- **An import keeps who first found a channel (23 December, the owner's yes):** `ytcollect channels import` and
  `channels add` take `-added-by admin|seed|discovery` (`admin` without it, as before). A mention channel imported with
  `-added-by discovery` moves up to full collection at 10%, like one discovery adds itself (D-076). For the November list
  on the new, empty database: until now every imported channel counted as listed by hand, so none could move up. And an
  import no longer takes a channel out of full collection: one already listed as core stays as it is, with its tier, when
  a list has it as a mention channel; `channels set` still moves it by hand. `yt.added_by` carries the value, as before. No
  migration, no new event or field, no extra requests to YouTube. Runbook §21.
- **Each video's comment coverage after every reading (23 December, the owner's yes; agreed with the master):** a reading of a
  video's comments changed nothing in the video's own event, so the store kept "not read" for videos whose comments were read.
  Now each reading sends a **partial** `content.post.v1` with the video's `ItemCoverage` and nothing else: the state,
  `comments_collected`, `comments_reported`, `completeness` and `synced_at` (when that reading ended). It goes at once when the
  state or a count changed, else at most once an hour per video. No `yt.*` event for it. The video's own `content.post.v1` now
  carries the same coverage, read from the database as it is written, so it is never older than the partial one. Videos read
  before this change are sent once, at most 500 every 5 minutes. Community posts: no coverage. No extra requests to
  YouTube. New: the table `comment_reads` (migration `0038`), the outbox kind `comment_coverage`, the scheduler task
  `comment coverage catch-up`. Runbook §16.
- **The answer to each erasure request (22 December, the owner's yes; contracts v1.15.0):** once an erasure is finished
  everywhere, yts says so on `lifecycle.erasure_outcomes.v1` (key `<request_id>:yts`): `DONE`, `NOTHING_HELD` or `REFUSED`.
  Only in `apply` mode. It waits for both passes, the records published again and the tombstone, a full read of
  `yts/keep/`, the archive scrub, and the webhook copy of the ID; not for `yts/30d/` (gone within 30 days). A request whose
  replacement already stands for another account is now refused; before, the two accounts would have become one. The
  topic must exist and yts needs write access to it before the switch to `apply`; without them only the answers wait. New: migration
  `0037` (four columns on `erasure_requests`), the scheduler task `erasure answers`, the metric `yt_erasure_outcomes`.
  `yt_erasure_oldest_pending_seconds` now also counts requests done and not answered. The `sb-contract` header says
  v1.15.0. No other event changes. Runbook §8.
- **The capacity planner counts repeats (22 December, the owner's yes):** a job that comes back within the day counts as often
  as it runs. Before, each counted once a day. In steady state the planner saw about 25% of a tier A channel's requests and
  41–44% of a tier B channel's. So `yt_capacity_demand_per_hour`, `yt_capacity_recommended_ips` and usually
  `yt_capacity_stretch` go up; the work itself is what it was. What it means for the November figures (17 and 62 IPs) is in
  `master/yts-coverage-sizing.md`. Runbook §7.
- **Comments on clients' community posts (22 December):** every 45 minutes under 2 days old, every 3 hours until day 3, as on
  videos. Same setting, off by default.
- **Hourly checks for the channels clients watch (22 December, the owner's yes):** a hot channel's Videos, Shorts, Live and
  Posts tabs are read every hour, and comments on its videos every 45 minutes under 2 days old, every 3 hours until day 3.
  Same setting, off by default (`relay.accountRequests.enabled`). New: `worker.commentCountSkip` (off), table
  `comment_counts` (migration `0036`), metrics `yt_comment_count_checks_total` and `yt_comment_scans_skipped_total`. No event
  changes. Runbook §31.
- **The channels clients watch (22 December, D-088):** yts can read `registry.account_request.v1` (consumer group
  `yts-requests`) and keep each channel it already collects in tier A until it is released, at most 300 at once. Off by
  default: `relay.accountRequests.enabled`. New table `hot_channels` (migration `0035`), metrics `yt_hot_channels`,
  `yt_hot_channels_cap` and `yt_account_requests_total`, alert `HotChannelsAtCap`. No event changes. Runbook §31.
- **Object storage inside the cluster (22 December, the master's rehearsal of the new server):** the S3 endpoint may now be
  plain `http://` when its host ends in `.svc` or `.svc.cluster.local` (Garage, D-090), as well as this machine. Any other
  host still needs https. One check covers every reader (media, raw responses, erasure, raw scrub, archive), and yts
  builds no public or presigned URLs. The chart's network policy also reads the endpoint's port at install. PostgreSQL and
  Kafka still need TLS, checked against the platform's CA.
- Stated country code (the master, 21 December; D-101, signal 1): `content.account.v1` now carries
  `stated_country_code`, the ISO 3166-1 alpha-2 code, beside `stated_country`, for listed channels and commenters. The
  website shows the country as a name in the page's language (Arabic for yts), not a code, so the name is looked up in
  CLDR's Arabic and English region names (plus a few newer spellings, such as Türkiye and North Macedonia). Empty when
  the channel states none, or the name is unknown or shared by two countries. No schema change.
- Erasure follow-ups (the master, 20 December): (1) raw files under `yts/keep/` naming an erased account are rewritten
  as the archive is: the profile parts go, the ID becomes the replacement where it appears, the videos, posts and
  comments stay as written; a file holding nothing but the account's profile is deleted. New raw files naming one are
  stored rewritten. The scheduler's new task `raw scrub` (every 10 minutes, `-raw-scrub-budget`, default 1,000 files)
  reads each `keep/` file once and indexes the accounts it names by keyed hash; an erasure rewrites the files already
  indexed at once. The raw bucket's key needs list and delete on `yts/keep/` too (the master: Garage's read and write
  grants already cover them). (2) Each request runs twice, the
  second pass 10 minutes after the first, and the plain ID is cleared only after it; the daily audit is not relied on.
  The worker, relay and push receiver now reload the suppression list every minute (the relay did every 10 minutes,
  the push receiver hourly). A request waiting for its second pass keeps one tombstone in the outbox, not two. Schema:
  migration 0034 adds `erasure_requests.first_pass_at` and the tables `raw_files` and `raw_accounts`. Runbook §4, §8.
- Personal-data erasure (the owner, D-098; contracts v1.8.0): the relay reads `lifecycle.erasure.v1` (group
  `yts-erasure`, YouTube accounts only). An erased account's profile and its history, profile pictures and banners,
  badges, the links and accounts found on its page and its candidate are deleted. Its videos, posts, playlists, comments
  and media stay, as written, with the replacement ID in place of the account, and go out again with a newer version.
  A tombstone goes to `content.account.v1`, `content.account_snapshot.v1`, `yt.channel.v1`, `yt.channel_snapshot.v1`
  and `yt.author_profile.v1`. The suppression list keeps the account's keyed hash with its replacement, so later
  comments by it are stored under the replacement and nothing about it is stored again. Mode `relay.erasure.mode`:
  `record` by default (counts what each request would change, erases nothing), `apply` once the owner switches it.
  Schema: migration 0033 adds `suppression_list.replacement` and six columns to `erasure_requests`, and widens two of its
  CHECKs (kind `account`, status `recorded`). Metrics `yt_erasure_records_total{result}` and `yt_erasure_mode{mode}`.
  `ytcollect erase` is retired; the older delete-everything erasure stays only for entries made before D-098. Runbook §8.
- Commenters' profile pictures (the owner, D-097): every commenter's and reply author's picture is downloaded once, at
  176 px, and again only when its path changes (host and size options ignored), and goes out as media with role
  `PROFILE_PICTURE` owned by the commenter's channel (`yt:account:<channel>`), as monitored channels' pictures do. Queued
  in spare time (P4) by each comment read and by enrichment; same client, exits and pacing as comments. Schema: migration
  0032, new table `author_avatar_checks` (the last path looked at per commenter, and whether it existed). Metrics
  `yt_commenter_avatars{state}` and `yt_commenter_avatars_24h`. The chart's `relay.media.kinds` default now includes
  `author_avatar`, so they are handed to analysis like channels' pictures. No contract change needed. Runbook §17.
- Analysis's discovered keywords (D-094, REQ-027; contracts v1.7.0): the relay reads
  `analysis.discovered_keywords.v1` (same group `yts-analysis`). Each term is matched and searched like a variant at
  lower trust: a spelling the list already has stays the list's, ambiguous terms count only beside another keyword,
  searches come after the list's (best score first, website only, every 6 hours), and a term stops at its expiry unless
  pinned, or at a tombstone. Schema: new table `discovered_keywords`, new column `search_terms.discovered`, new index
  `analysis_variants_normalized`. Metric `yt_discovered_keywords{state}`. Runbook §30.
- Analysis's candidate scores: the relay reads `analysis.candidate_score.v1` (same group `yts-analysis`). A waiting
  candidate check moves by its band: high first, low last, the rest in turn. Nothing is dropped, and yts's own check
  still decides. Schema: new table `candidate_scores` and function `score_rank`; the queue's rank triggers take the score
  into account. Erasure and the privacy audit cover the table. Metric `yt_candidate_scores{band}`. Runbook §30.
- Analysis's keyword variants: the relay reads `analysis.keyword_variants.v1` (group `yts-analysis`, `relay.analysis`, on
  with the relay). Each message replaces one keyword's variants, a tombstone drops them, an older version is ignored, and
  ambiguous ones count only beside another keyword and aren't searched. Schema: new tables `analysis_variant_sets` and
  `analysis_variants`. Metrics `yt_analysis_variant_sets`, `yt_analysis_variants{type}`. Runbook §30.
- The shared keyword list (contracts v1.5.0): the scheduler imports the Secret `keyword-list` (key `keywords.tsv`, mounted
  at `/etc/yts-keyword-list/`, optional) every 10 minutes when it changed, add-only. Each group becomes one keyword, each
  line a spelling in its language; matches report `contracts.KeywordID`. Production sets `scheduler.keywordList.secret:
  keyword-list`. Schema: `keywords.list_group` (new column) and the source value `list`. Contracts module bumped from
  v1.2.0 to v1.5.0 (additions only), so contract messages now carry `sb-contract: 1.5.0`. Runbook §30.
- Commenters' avatars (the master, 20 December): the picture URL stays for every commenter; the image is downloaded only
  when the commenter's channel is a candidate (not ruled out) or listed. Production's `worker.mediaHold` is now empty
  (it held `author_avatar`). No schema change. Replaced the same day by D-097: every commenter's picture (above).
- Every discovery route (the owner, 20 December):
  - `-suggested-daily=-1` and `-fb-daily=-1` (chart: `worker.suggestedDaily`, `scheduler.fbDiscovery.dailyLimit`) remove
    the daily limits; production uses both (D-008, D-092, confirmed by the master on 20 December).
  - An optional `websub.ingress` (Traefik on k3s; exact callback path only).
  - New gauges `yt_discovery_new_24h{source}` and `yt_discovery_candidates_by_source{source}`.
  - The production values list what each route needs.
  - Runbook §29.
- The channel score (the owner, 20 December): reach, Iraq relevance and activity give a 0-1 score and the tier (A ≥ 0.80,
  B ≥ 0.72, C below, D after 180 days without an upload), at admission and in the weekly tiers task; tiers set by hand
  stay. Migration `0027` adds `channels.score`; `ytcollect channels list` gains a SCORE column. `yt.channel.v1` is
  unchanged. Runbook §28.
- The Iraq filter (the owner, 20 December): candidates get a relevance (rules `region-IQ`, `phone-964`, `dialect-iq`,
  `lang-ckb`, `recent-matching`, matched keyword IDs, and a score) in `discovery.candidate.v1`. Migration `0026` adds
  `candidates.relevance_score`, `relevance_rules`, `relevance_keywords`, `channels.relevance_score`, and ranks a
  discovered channel scoring under 0.3 last in the queue. Runbook §27.
- Trending in Iraq (the owner, 20 December): the job `trending` (hourly) reads the website's trending page for IQ and,
  with an API key, the API's most-popular chart for IQ. Migration `0025` adds `trending` to `search_hits.engine`;
  candidate source `trending`. Runbook §26.
- Search (the owner, 20 December): hashtag pages for one-word terms (migration `0024` adds `hashtag` to
  `search_hits.engine`; candidate source `hashtag_search`); extra spellings from a plain list (`ytcollect keywords
  import-variants`, or the chart's `scheduler.variants` ConfigMap; migration `0024` adds `keyword_variants.source`).
  Runbook §25.
- Linked and mentioned channels (the owner, 20 December): YouTube channels linked from channels' About panels,
  descriptions and commenters' profiles (source `link`), and mentioned in video titles and descriptions (source
  `mention`), become candidates; handles are resolved by the `handin` job. New candidate source values only; no schema
  change. Runbook §24.
- Candidates from the other collectors (the owner, 20 December): the relay reads `discovery.candidate.v1` aimed at yt (new
  consumer group `yts-discovery`; needs read access) and hands them to the candidate check. Migration `0023` adds
  `candidates.handoff_by`, `handoff_from`, `handoff_source` and the table `candidate_inputs` (yts's own); new job kind
  `handin`; chart values `relay.discovery.handIn` (on) and `relay.discovery.group`. Runbook §23.
- Cross-platform hand-offs (the owner, 20 December): migration `0022` adds the table `platform_links` (yts's own). Accounts
  on Facebook, Instagram and TikTok seen in channels' About links and descriptions and in commenters' profiles go out
  once each as `discovery.candidate.v1` (target fb, ig or tt; source PROFILE_LINK). New outbox kind `xcandidate`, with no
  yt.* message. Runbook §22.
- Go 1.27.5 (20 December): the image scan failed on six standard-library vulnerabilities fixed in 1.27.5 (CVE-2026-97044
  and others); go.mod and the build image (pinned by digest) move to 1.27.5.
- Identities (the owner, 20 December): content.comment's author reference now carries `verified` when the comment showed
  badges. `ytcollect export` keeps authors' IDs and names; `-pseudonymize` (and the `pseudonymize_exports` setting) only
  add `author_key` beside them.
- Discovered channels (the owner, D-076 option 2, 14 November): a non-Iraqi channel discovery admits is a core channel
  once at least 10% of its recent uploads match (it was 30%); below that it stays a mention channel. A mention channel
  discovery admitted moves to core when its feed shows 10% or more of its latest uploads matching. The values of
  `channels.kind` and `channels.tier` are unchanged; only which value a discovered channel gets. Runbook §21.
- The outbox keep (14 November): chart value `scheduler.outboxKeep` and scheduler flag `-outbox-keep` (default 168h,
  unchanged: the owner's 7 days). Runbook §16.
- Incident switches for the scheduler (14 November, the master's ask during the database restarts): chart values
  `scheduler.pauseTasks` (flag `-pause-tasks`) and `scheduler.replicas` (0 pauses it; the chart refuses more than 1).
  Production values unchanged. Runbook §7.
- The commenter graph (same day): the daily task now writes only new pairs and pairs whose count or last sighting
  changed, instead of rewriting every row of `channel_links_graph`. Same contents; far less WAL and fewer dead rows.
- The scheduler's last runs (14 November, with the master's yes): new settings rows `scheduler/last/<task>` (yts's own) for
  the tasks an hour or more apart; a restart no longer re-runs the daily and weekly tasks (so the tiers are recomputed
  weekly as planned, not at every deploy). New metric `yt_capacity_report_timestamp_seconds`, new alert
  `CapacityPlanStale` (24 alerts now).
- Suggested videos in discovery (the owner, 14 November): the watch page's side list is parsed (no extra request); a
  suggestion matching the Iraq keywords from an unknown channel becomes a candidate with the new source value `suggested`
  (`candidates.sources`, no schema change), at most 500 a day (`worker.suggestedDaily`, `-suggested-daily`). New metric
  `yt_discovery_suggested_24h`, new fill-rate field `watch.suggestions`.
- The proxy list (14 November): plain `HOST:PORT:USER:PASS` lines are accepted, and an exit is its login and address, so
  two logins on one host and port are two exits (before, they were refused as duplicates and the worker would not start).
  Exit IDs (`px-…`, in metrics and `ytcollect proxies`) include the login now, so they changed once.
- Facebook discovery (D-065): migration `0021` adds the table `fb_candidates` (yts's own: the links sent and the
  collector's answers); the metric `yt_fb_candidates{result}`; the scheduler flags `-fb-url`, `-fb-key-file`, `-fb-daily`
  and the chart's `scheduler.fbDiscovery` and `networkPolicy.egress.fbDiscovery`.
- Community post images (fix 21, 13 November; the owner's "all platforms media"):
  - migration `0020` adds the column `posts.image_urls` and the media kind `post_image` (the `media` table's kind check);
  - `yt.post.v1` gains the field `image_urls` (24), an addition `buf breaking` accepts;
  - post images go out as `content.media.v1` records (role `MEDIA_ROLE_CONTENT`, owner the post) and are handed to analysis
    like thumbnails (`relay.media.kinds` now lists `post_image`), then deleted once analysed. They are erased with the post or
    its channel.
- The queue's order (D-052), on yts's own `schedule` table only:
  - Migration `0017` moves feed and tab checks to P0.
  - Migration `0018` adds the column `schedule.tier_rank`, the function `queue_tier_rank` and two triggers that keep it in
    step with the channel's tier, and rebuilds the index `schedule_due` on (priority, tier_rank, due_at).
  - Migration `0019` moves the rows already queued, by the rule the workers now follow: a job's priority follows what it
    does each run.

  The capacity planner counts C, D and M's later video readings as refreshes it can slow, as the handler already did.
- `content.account.v1`: a monitored channel whose page gave neither a title nor a handle is sent as a partial account
  (`envelope.partial`, as for commenters without a name) instead of being refused. A channel page without a title is now
  recorded as a parse failure even when it has tabs.
- `ytcollect health` adds the overdue work by tier, kind and priority, and how much of each tier's the 10 busiest channels hold
  (counts only). `yt_outbox_oldest_unsent_seconds` no longer counts refused events (they are `yt_outbox_failed`): 3 refused
  events kept `OutboxBacklog` firing.
- Go 1.27.4 (11 November): `go.mod` and the build image (`golang:1.27.4-trixie`, pinned by digest), for GO-2026-6859 (a race
  in `net/http` when a request body hits `MaxBytesReader`'s limit). Nothing else changes.
- `ytcollect proxies` splits blocks into page and player blocks: migration `0016_proxy_player_blocks.sql` adds
  `proxy_health.player_blocks`. The capacity plan adds `demand_by_kind` (its log line: `top_kinds` and `spare_debt_hours`), and
  the scheduler exports `yt_capacity_fixed_per_hour`, `yt_capacity_stretchable_per_hour`, `yt_capacity_spare_time_per_hour` and
  `yt_capacity_spare_debt_hours`.
- The capacity planner (11 November, after the first plan on `519c220`): a stopping worker marks its announcement stopped
  (new field `stopped` in `capacity/<worker>`), so a restart no longer counts its IPs twice for 15 minutes. The P4 backlog
  (images, enrichment) is no longer freshness debt: `capacity_reports.debt` and `yt_freshness_debt_hours` leave it out, and
  `spare_debt_hours` reports it apart.
- The quarantine rule (11 November, the owner: "ok fix the quarantine rule"): a day counts only after 3 page blocks (player
  blocks never count), and an IP is quarantined after 3 such days in a row. Migration `0015_proxy_quarantine.sql` adds two
  columns to `proxy_health` (`quarantined_since`, `released_at`): a quarantine outlives a restart, and the new command
  `ytcollect proxies` (list, `release ID`, `release -all`) lifts it. New gauge `yt_proxies_reporting` and alert
  `AllProxiesQuarantined` (from the database, through the scheduler). While no IP is usable, the worker takes no jobs.
  Runbook §7.
- The capacity planner leaves the lowest-priority work (P4: images and commenter enrichment) out of its demand: it runs in
  the time left and never slows a refresh; `spare_time_per_hour` in the log and `capacity_reports.detail`.
- The media hand-off (11 November, the owner: "yes", and avatars and banners "collect them for analysis then delete them as
  well"): channel avatars and banners are handed off and deleted like thumbnails, by default. New relay flag `-media-kinds` and
  chart value `relay.media.kinds` (default `[thumb, avatar, banner]`; `author_avatar` adds commenters' avatars). Turning the
  hand-off on in production is `relay.media.handoff: true`. Runbook §17.
- The capacity planner (11 November, the owner's decision to refresh less often): supply counts each answer's time and 70% busy
  (about 933 requests an hour per IP at 2 s, was 1,440); demand uses each job kind's cost measured over the last day; the stretch
  is what fits the IPs, moving at most 1.5 times an hour. New-upload detection (the feeds and tab checks) is no longer stretched
  at any tier. New: the scheduler's `-min-stretch` flag and chart value `scheduler.minStretch` (default 1), and `fixed_per_hour`,
  `stretchable_per_hour`, `min_stretch` and `measured_cost` in `capacity_reports.detail`. `yt_capacity_demand_per_hour` now
  means the demand without any stretch. Runbook §7.
- `ytcollect report` (11 November): the IP counts now allow 0.7 s for each answer on top of the gap (an IP makes about 1,333
  requests an hour at 2 s, not 1,800), so they come out about a third higher; new fields `proxies` and `peak_use` (the busiest
  hour against what the worker's IPs can make), and a note when that is 90% or more, saying the counts are a floor.
- The relay's `-transactions` flag and the chart value `relay.transactions` (default `true`, as before). `false` sends each
  batch without a Kafka transaction (idempotent sends), for a Kafka that can't grant the transactional ID; runbook §16.
- REQ-023 and REQ-024: migration `0014_leases.sql` (a new table `leases`); the migrate command's `-wait` flag (45 minutes) and the
  chart's `migrate.waitForSlot` and `migrate.activeDeadlineSeconds` 3600 (give `helm upgrade` `--timeout 60m`); the relay's
  `-idle` now means the longest idle wait (30 seconds); the metric `yt_relay_up` now means "holds the lease"; runbook §18. The
  database tests now make a database per test instead of a schema, so the test role must be allowed to create databases.
- Fix 12, PR 7: migration `0013_media_handoff.sql` (five new columns on `media`, a new table `media_acks`); the relay publishes
  `content.media.v1`, `content.media.ready.v1`, `content.media.deleted.v1` and `yt.media.v1`, and **reads**
  `content.media.processed.v1` in consumer group `yts-media`; relay flags `-media-handoff`, `-media-keep`, `-media-group`,
  `-media-consumers` and chart values `relay.media.*`; metrics `yt_media_handoff`, `yt_media_past_deadline`,
  `yt_media_announced_total`, `yt_media_acks_total`, `yt_media_deleted_total`, `yt_media_delete_failures_total`; alert
  `MediaPastDeadline`; runbook §17. One change of meaning: `yt_media_bytes` now counts only files still in storage. Image
  downloads now appear in the provenance trail (operation `image`).
- Fix 12, PR 6: the scheduler's hourly "coverage roll-up" task; candidates and coverage go to `discovery.candidate.v1` and
  `collection.coverage.v1`.
- Fix 12, PR 5: the chart's `yts-relay` Deployment and Service (off by default and in production values), values `relay.*`, the
  ops port 9103 in the ServiceMonitor and NetworkPolicy.
- Fix 12, PR 4: the command `ytcollect relay` (a new long-running service: ops port 9103; the chart adds it in PR 5), the
  `YT_KAFKA_DIR` setting, the metrics `yt_relay_*` and `yt_outbox_failed`, the alerts `OutboxBacklog` and `OutboxRefused`, the
  runbook's §16, and the Go dependency franz-go (the Kafka client).
- Fix 12, PR 3: the `yt.*` message definitions (`proto/securebrand/yt/v1/yt.proto`, package `securebrand.yt.v1`), their generated
  Go code (`gen/go`) and a CI job `proto`. The topics already exist; nothing is registered.
- Fix 12, PR 2: the command `ytcollect outbox` (and `outbox check`), read-only; the Go dependency
  `github.com/abdullah95k/securebrand-contracts` v1.2.0 (the platform contract, with the Protobuf library it needs).
- Fix 12, PR 1 ([#60](https://github.com/Abdullah95k/securebrand-microservices-youtube/pull/60), merged): two tables
  (`event_outbox`, `outbox_state`) in migration `0012`; no existing table changed. The scheduler deletes sent outbox rows 7 days
  after sending (the owner's answer); unsent rows stay. Metrics `yt_outbox_unsent` and `yt_outbox_oldest_unsent_seconds`. Erasure
  also deletes an item's outbox rows.
- Fix 16: `ytcollect version`, the metric `yt_build_info`, OCI labels on the image, and a release workflow that publishes
  `ghcr.io/<owner>/yts` only when a `v*` tag is pushed.
- Fix 14: the Helm chart; a storage `prefix` setting (media under `yts/`); a `runbook_url` on every alert.
- Fix 17: `YT_POSTGRES_DIR` (the platform's credential files). Each command connects as the owner, app or read-only role; `migrate`
  grants the app and read-only roles. Without TLS, a connection to another machine is refused. Compose is unchanged.
- Fix 13: the image runs as user 65532, not root. Secret files must be readable by 65532: owned by it on a server, or through the
  pod's fsGroup on Kubernetes. The Compose runbook has a new `chown` step. Phase 0 images already built are unaffected.
- Fix 8 adds the worker settings `YT_RAW_STORAGE_FILE`, `-raw-sample` and `-raw-30d`, and the metrics `yt_raw_objects_total` and
  `yt_raw_bytes_total`. `parse_failures.raw_ref` is now filled. Raw files hold what the page shows, personal data included, and
  erasure doesn't reach them.
- Fix 5 adds three tables (`usage_hourly`, `usage_channel_daily`, `db_sizes`), the command
`ytcollect report`, the worker flag `-backfill-days`, and a `backfill_days` field in the workers' capacity record. Nothing was renamed
or removed. The outbox migration moves to `0012`.

## Reports for the master session (6 November)

In [`docs/master/`](master/):

| File | What |
|---|---|
| `yts-field-inventory.md`, `.yaml` | Every field yts collects |
| `yts-operations.md` | Components, deployment, proxies, resources, reliability |
| `yts-contract-notes.md` | The Kafka outbox plan, the archive and ClickHouse, the API terms. **REQ-004** answers at the end |
| `yts-gaps.md` | Gaps against the service standard, and the plans |
| `yts-contract-review.md` | **REQ-013**: the review of the contract draft v0.1 |
| `yts-contract-adoption.md` | **REQ-021 and fix 12**: the plan for the outbox, the relay and the `content.*` mapping on contract v1.2.0, with the topics, keys and retention, the master's answers (6 November) and the build order (seven PRs, about 4–5 weeks) |
| `yts-fixes.md` | REQ-010 progress, one row per fix |
| `yts-ips-discovery-media.md` | **D-060**: what 44 IPs change and what to read; how discovery finds channels; media for analysis (why videos can't be handed over within the rules); **CLIENT-REQ-020**: count readings and comment picking |

Waiting: `ytprobe-detect`'s memory (REQ-004 §5), from the owner's `docker stats` readings.

**Open questions (7 November):**
- For the master: may yts's Kafka user use consumer group `yts-media` to read `content.media.processed.v1` (the media
  acknowledgements)? The relay reads it only once Kafka is there.
- For the owner: yts also downloads channel avatars, banners and commenters' avatars, and keeps them. Only thumbnails are handed
  to analysis and deleted after it (and post images once fix 21 collects them). Keep downloading the others, or stop?
  **Answered 11 November (D-050)** for listed channels' avatars and banners: handed off to analysis and deleted, like
  thumbnails. Commenters' avatars are still downloaded and kept; the relay's `-media-kinds` can hand them off too if the
  owner wants.

## Standing rules (from the owner, 5 November)

- Never rename or remove tables, fields, schemas or endpoints others use; additions are fine, and each is reported.
- Nothing heavy on the shared pilot server without the owner's approval. Don't restart or rebuild yts containers there without telling
  the owner.
- Propose, then build.
- **Who can say yes (the owner, 26 December):** "From now on the platform session's yes counts for technical changes that cost no
  money, delete nothing and need no account or key." Everything else still needs the owner's own yes: money, more addresses,
  deleting, accounts or keys, and how yts reaches YouTube.
