---
title: Collecting a profile
audience: operator
order: 135
---

# Collecting a profile

`htcondor-api` is a Go program, and Go programs can be asked what they
are spending memory and CPU on. This page takes you from "the daemon is
using 4 GB and I do not know why" to a handful of files a developer can
open. Part of the [HTTP API + MCP server](index.md) documentation.

You need a shell on the host running the daemon, permission to edit its
configuration and restart it, and `curl`. **You do not need Go
installed.** The summaries in this page are readable as plain text;
opening the full files needs `go tool pprof`, and that is the job of
whoever you send them to.

## Start with the numbers you already have

If this access point is already scraped by Prometheus, the answer to
"what kind of problem is this" may be on `/metrics` before you change
anything. It needs an API key carrying the `metrics` scope — see
[Metrics and usage statistics](metrics.md).

```bash
curl -s -H "Authorization: Bearer $KEY" "$AP/metrics" \
  | grep -E '^(process_resident_memory_bytes|go_goroutines|go_memstats_(heap_alloc|heap_inuse|heap_released|sys)_bytes) '
```

| Metric | What it is |
| --- | --- |
| `process_resident_memory_bytes` | RSS, as the kernel charges it. This is what `top` shows and what the OOM killer counts. Linux only — it is read from `/proc`. |
| `go_memstats_heap_alloc_bytes` | Live Go heap: objects allocated and not yet collected |
| `go_memstats_heap_inuse_bytes` | Heap memory Go is holding in spans, live or not yet reused |
| `go_memstats_heap_released_bytes` | Heap memory Go has handed back to the kernel |
| `go_memstats_sys_bytes` | Everything Go has reserved from the kernel, heap and otherwise |
| `go_goroutines` | How many goroutines are running |

Those six split the problem three ways, and the split decides which
profile to take:

- **`heap_alloc` climbing alongside RSS.** Something is allocating and
  holding. Take a **heap** profile.
- **`heap_alloc` flat, RSS high.** The Go heap is not what grew. Either
  Go has freed memory without returning it (compare `heap_released`), or
  the memory is outside the Go heap — a cgo library, or mapped files.
- **`go_goroutines` climbing and never falling.** A goroutine leak. Take
  a **goroutine** profile. This is usually a memory answer too: each
  goroutine holds a stack and whatever it still refers to.

If you do not already scrape `/metrics`, do not set up an API key just
for this. The heap profile below prints the same runtime numbers, and
you are about to enable it anyway.

## Turning the profiler on

One setting, and it is unset by default — until you set it, nothing is
bound and the endpoints do not exist:

```
# /etc/condor/config.d/99-htcondor-api-pprof.conf
HTTP_API_PPROF_LISTEN_ADDR = 127.0.0.1:6060
```

It is read once, at startup, so this needs a restart and not a
reconfigure:

```bash
condor_restart -daemon htcondor-api
```

`condor_reconfig` will not turn it on, but it will tell you so rather
than appearing to work — it logs *"these parameters changed but are only
read at startup; the running server still uses the old values"* and
names the setting.

> **The restart is the awkward part of this.** A daemon that grew to
> 4 GB over a week comes back as a fresh one, and the state you wanted
> to photograph is gone. So before you restart: record the numbers
> above, note how long it had been running (`ps -o etime= -p $(pgrep -f
> htcondor-api)`), and expect to wait for the growth to happen again. If
> you can, turn this on at the *start* of the week you plan to debug.

Check that it came up:

```bash
ss -ltnp | grep 6060
curl -s 'http://127.0.0.1:6060/debug/pprof/heap?debug=1' | head -1
```

```
heap profile: 4521: 283928064 [91204: 1839923712] @ heap/1048576
```

The daemon log says so too: at startup it logs **"Serving pprof
profiling endpoints"** with the address it bound.

## Reaching it from your own machine

The address above is loopback on purpose. There is **no authentication
in front of these endpoints**: anyone who can reach the port can read
profiles and make the daemon spend CPU producing them. Bind it to
`127.0.0.1` and forward it over SSH rather than opening it up:

```bash
ssh -N -L 6060:127.0.0.1:6060 you@ap.example.edu
```

Leave that running, and `http://127.0.0.1:6060/...` on your own machine
is the daemon's profiler. Every command below works unchanged from
either end of the tunnel.

If you bind something other than a loopback address, the daemon starts
anyway — a container reached through `exec`, or a host on a management
network, are real cases — but it logs a warning saying what you have
exposed.

## Taking the snapshots

Name the files for the host and the moment. These get attached to a
message and read a week later by someone with several of them, and a
file called `heap` tells that person nothing:

```bash
host=$(hostname -s)
stamp=$(date -u +%Y%m%dT%H%M%SZ)

curl -s -o "$host-heap-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/heap
```

That file is the gzipped protobuf `go tool pprof` reads. It is what you
send.

| Symptom | Take | Command |
| --- | --- | --- |
| Memory grows and stays | `heap` | `curl -s -o "$host-heap-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/heap` |
| Lots of GC, CPU burnt collecting | `allocs` | `curl -s -o "$host-allocs-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/allocs` |
| Goroutine count climbing | `goroutine` | `curl -s -o "$host-goroutine-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/goroutine` |
| CPU pinned | `profile` | `curl -s -o "$host-cpu-$stamp.pb.gz" 'http://127.0.0.1:6060/debug/pprof/profile?seconds=30'` |

`heap` is what is live *now*; `allocs` is everything allocated since the
daemon started, including what has long since been freed. For "why is it
holding 4 GB" you want `heap`. For "why is it so busy" you may want both
`allocs` and `profile`.

The CPU profile samples for the full `seconds=30` before it answers
anything, so that `curl` sits there for thirty seconds looking hung. It
is not. Do not interrupt it — a profile cut short arrives as a truncated
file, and `pprof` reports that as a corrupt archive rather than as the
interruption it was.

> `block` and `mutex` appear in the endpoint list and will come back
> **empty**. Both need a sampling rate the runtime leaves at zero, and
> this daemon does not raise it. An empty one is not a sign that nothing
> is contending.

## Two snapshots, an hour apart

For a leak, one profile is much less useful than two. A single heap
profile says what is allocated; a pair taken an hour apart says what
*grew*, and that difference is the actual diagnosis. Take a series and
send the lot:

```bash
host=$(hostname -s)
for i in $(seq 1 6); do
  stamp=$(date -u +%Y%m%dT%H%M%SZ)
  curl -s -o "$host-heap-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/heap
  curl -s -o "$host-goroutine-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/goroutine
  echo "$stamp $(curl -s 'http://127.0.0.1:6060/debug/pprof/heap?debug=1' | grep '^# HeapAlloc')"
  sleep 3600
done
```

Run it under `screen` or `tmux`, or with `nohup`. The `echo` line gives
you a running log of the heap size next to the file that captured it, so
you can see whether the window you recorded actually contains the
growth.

## Reading them without Go

Add `?debug=1` and the same profiles come back as text instead of
protobuf. This is how you check you have captured something real before
sending it, and sometimes it is the whole answer.

Every heap profile carries the runtime's own counters at the end — the
same numbers `/metrics` reports, with no API key needed:

```bash
curl -s 'http://127.0.0.1:6060/debug/pprof/heap?debug=1' | grep '^# '
```

```
# Alloc = 1402336512
# TotalAlloc = 184739282944
# Sys = 1975189504
# HeapAlloc = 1402336512
# HeapSys = 1836056576
# HeapInuse = 1452048384
# HeapReleased = 213909504
# HeapObjects = 8420137
# NumGC = 4871
```

`HeapAlloc` is the live heap, `Sys` is everything taken from the kernel,
and `HeapReleased` is what has been given back. `Sys` far above
`HeapAlloc` with a large `HeapReleased` is memory Go has finished with;
the same gap with `HeapReleased` near zero is memory it still intends to
use.

For a goroutine leak the first line is the whole headline:

```bash
curl -s 'http://127.0.0.1:6060/debug/pprof/goroutine?debug=1' | head -1
```

```
goroutine profile: total 3
```

Take that number a few times over an hour. If it climbs and never comes
down, the stacks underneath it say where — each block is prefixed by how
many goroutines are sitting at that exact stack, so the leak is normally
the block with an implausible count.

The body of a text profile is stack traces with counts and byte totals
against them, which is readable if you know the code and is mostly for
the developer. Note the header line — `@ heap/1048576` above — which
names the sampling rate: a heap profile is a statistical sample of
allocations, not a census of every object.

## What is actually in these files

Worth knowing before you attach them to a message that leaves your site.

A profile records **stack traces and byte counts**, not the contents of
what was allocated. Function names, source file paths and line numbers
from the build are in there; job submissions, file contents, tokens and
passwords are not. `goroutine?debug=2` additionally prints each
goroutine's raw argument words, which are pointers and small integers
rather than strings.

`/debug/pprof/cmdline` returns the daemon's command line, NUL-separated:

```bash
curl -s http://127.0.0.1:6060/debug/pprof/cmdline | tr '\0' ' '; echo
```

That one is worth a glance before sending, since a site that passes
anything revealing on the command line would be passing it here too.

## Sending them

Attach the `.pb.gz` files as they are — they are already compressed, and
re-compressing them saves nothing. Send with them:

- **The version.** `htcondor-api -version`.
- **How long it had been running** when you took them, and what the
  daemon was doing — a nightly bulk submission, a thousand idle MCP
  sessions, a mirror catching up — since a profile with no workload
  attached to it is a list of function names.
- **The `# HeapAlloc` line** from each snapshot, or the log from the
  loop above. It tells the reader which files bracket the growth before
  they open any of them.
- **The RSS** at the same moments, from `/metrics` or `ps`, if the
  problem is that RSS and the Go heap disagree.

## Turning it back off

Remove the setting, or comment it out, and restart:

```bash
condor_restart -daemon htcondor-api
```

The port is loopback-only and the exposure is modest, but it is a real
one: anyone with a shell on that host can ask for a 30-second CPU
profile whenever they like. Leaving it on is a decision to make
deliberately rather than by forgetting.

## The endpoints

All of them are under `/debug/pprof/` on the address you configured, and
all take `?debug=1` for text.

| Path | What it holds |
| --- | --- |
| `/debug/pprof/` | An HTML index listing the profiles and their current counts |
| `/debug/pprof/heap` | Live heap, sampled |
| `/debug/pprof/allocs` | Everything allocated since startup, sampled |
| `/debug/pprof/goroutine` | Every goroutine's stack; `?debug=2` for the panic-style dump |
| `/debug/pprof/profile` | CPU, sampled over `?seconds=` (30 by default) |
| `/debug/pprof/threadcreate` | Stacks that led to new OS threads |
| `/debug/pprof/block`, `/debug/pprof/mutex` | Contention — empty here, see above |
| `/debug/pprof/trace` | An execution trace over `?seconds=`; needs `go tool trace` to read |
| `/debug/pprof/cmdline` | The daemon's command line |
| `/debug/pprof/symbol` | Resolves addresses to names, for tooling |

## Where to go next

- [Metrics and usage statistics](metrics.md) — the numbers that are
  always there, with no restart and no profiler
- [Configuration reference](config.md) — `HTTP_API_PPROF_LISTEN_ADDR`
  among every other setting
- [pprof's own documentation](https://pkg.go.dev/net/http/pprof) and
  [Profiling Go Programs](https://go.dev/blog/pprof), for whoever reads
  the files
