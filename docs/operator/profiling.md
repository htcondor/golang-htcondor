---
title: Collecting a profile
audience: operator
order: 135
---

# Collecting a profile

`htcondor-api` is a Go program, and Go programs have built-in profiling
capabilities to document how memory and CPU is being used.
This tutorial aims to help diagnose the memory usage of the server and
record traces a developer can utilize.
Part of the [HTTP API + MCP server](index.md) documentation.

To follow this tutorial, one needs a shell on the host running the daemon, permission to edit its
configuration and reconfigure it, and `curl`. **You do not need Go toolsets
installed.**

## Existing metrics

If the service is already scraped by Prometheus, some simple data is available
on the `/metrics` endpoint.
It needs an API key carrying the `metrics` scope; see
[Metrics and usage statistics](metrics.md).

```bash
curl -s -H @<(printf 'Authorization: Bearer %s\n' "$KEY") "$AP/metrics" \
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

From these metrics, we can tell various scenarios:

- **`heap_alloc` climbing alongside RSS.** Something is allocating and
  holding. Take a **heap** profile.
- **`heap_alloc` flat, RSS high.** The Go heap is not what grew. Either
  Go has freed memory without returning it (compare `heap_released`), or
  the memory is outside the Go heap — a C library, or mapped files.
- **`go_goroutines` climbing and never falling.** A goroutine leak. Take
  a **goroutine** profile. This usually looks like a memory leak too: each
  goroutine holds a stack and whatever it still refers to.

If you do not already scrape `/metrics`, do not set up an API key just
for this. The heap profile below prints the same runtime information.

## Turning the profiler on

By default, the profiler is disabled.  To enable, set `HTTP_API_PPROF_LISTEN_ADDR`:

```
# /etc/condor/config.d/99-htcondor-api-pprof.conf
HTTP_API_PPROF_LISTEN_ADDR = 127.0.0.1:6060
```

A reconfigure starts and stops the profiler:

```bash
condor_reconfig -daemon htcondor-api
```

A restart would replace the process whose memory is in question, so the
profiler can be turned on against a daemon that has already grown.

Check the daemon listens on the port:

```bash
ss -ltnp | grep 6060
curl -s 'http://127.0.0.1:6060/debug/pprof/heap?debug=1' | head -1
```

```
heap profile: 4521: 283928064 [91204: 1839923712] @ heap/1048576
```

The daemon logs the state as well: the log should say **"Serving pprof
profiling endpoints"** with the address it bound. An address that cannot
be bound -- a port already in use, or one below 1024, which the daemon
no longer has the privilege for -- is logged as an error and leaves the
profiler off. The same address stops the daemon at startup.

Setting it back to empty, or removing the line, turns the profiler off
on the next reconfigure. A profile being written when that happens is
allowed to finish.

## Reaching it from your own machine

The address above is loopback as there is **no authentication
in front of these endpoints**: anyone who can reach the port can read
profiles and make the daemon spend CPU producing them. Bind it to
`127.0.0.1` and forward it over SSH:

```bash
ssh -N -L 6060:127.0.0.1:6060 you@ap.example.edu
```

Leave the tunnel running, and `http://127.0.0.1:6060/...` on your own machine
is the daemon's profiler. Every command below works unchanged from
either end of the tunnel.

## Taking the snapshots

Snapshots of the heap can be taken using `curl`:

```bash
host=$(hostname -s)
stamp=$(date -u +%Y%m%dT%H%M%SZ)

curl -s -o "$host-heap-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/heap
```

That file is a gzipped binary format usable by the Go tooling; send it to the
developers.

Unlike a memory dump, the file holds no runtime data: no keys, usernames or
addresses. What is in it is function names, source paths and byte counts.

| Symptom | Take | Command |
| --- | --- | --- |
| Memory grows and stays | `heap` | `curl -s -o "$host-heap-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/heap` |
| Lots of GC, CPU burnt collecting | `allocs` | `curl -s -o "$host-allocs-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/allocs` |
| Goroutine count climbing | `goroutine` | `curl -s -o "$host-goroutine-$stamp.pb.gz" http://127.0.0.1:6060/debug/pprof/goroutine` |
| CPU pinned | `profile` | `curl -s -o "$host-cpu-$stamp.pb.gz" 'http://127.0.0.1:6060/debug/pprof/profile?seconds=30'` |

`heap` is what is live *now*; `allocs` is everything allocated since the
daemon started, including what has been freed. For "why is it
holding 4 GB" you want `heap`. For "why is it so busy" you may want both
`allocs` and `profile`.

The CPU profile samples for the full `seconds=30` before it answers
anything, so that `curl` sits there for thirty seconds looking hung.
Do not interrupt it; a profile cut short arrives as a truncated
file, and `pprof` reports that as a corrupt archive.

## Take multiple snapshots

For a leak, one profile is much less useful than two. A single heap
profile says what is allocated; a pair taken an hour apart says what
*grew*.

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

Run it under `screen` or `tmux`, or with `nohup`.

## Reading them without Go

Add `?debug=1` and the same profiles come back as text instead of
a binary format.

Every heap profile carries the runtime's own counters at the end - the
same numbers `/metrics` reports - with no API key needed:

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

For a goroutine leak the first line is the most useful:

```bash
curl -s 'http://127.0.0.1:6060/debug/pprof/goroutine?debug=1' | head -1
```

```
goroutine profile: total 3
```

Take that number a few times over an hour. If it climbs and never comes
down, the stacks underneath it say where routines are stuck.

## What is actually in these files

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

## Sending the profiles

Attach the `.pb.gz` files as they are — they are already compressed.
Send with them:

- **The version.** `htcondor-api -version`.
- **How long it had been running** when you took them, and what the
  daemon was doing — a nightly bulk submission, a thousand idle MCP
  sessions, a mirror catching up.
- **The `# HeapAlloc` line** from each snapshot, or the log from the
  loop above.
- **The RSS** at the same moments, from `/metrics` or `ps`, if the
  problem is that RSS and the Go heap disagree.

## Turning it back off

Remove / comment out the setting and reconfigure:

```bash
condor_reconfig -daemon htcondor-api
```

The port is loopback-only and the exposure is modest but
anyone with a shell on that host can ask for a 30-second CPU
profile whenever they like.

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
  exported via Prometheus
- [Configuration reference](config.md) — `HTTP_API_PPROF_LISTEN_ADDR`
  among other settings
- [pprof's own documentation](https://pkg.go.dev/net/http/pprof) and
  [Profiling Go Programs](https://go.dev/blog/pprof)
