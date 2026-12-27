# Session lifecycle contract

Tracking [#245](https://github.com/AlexStocks/getty/issues/245). Each binding owns
a fresh `internal/lifecycle.Lifecycle`. A worker captures that object before it
is scheduled and releases the same object. No generation is reopened.

| Transition | Owner and guarantee |
| --- | --- |
| Initializing → Opening | Startup registers with `grWG` before calling application configuration. Client admission and Client.Close share the pool lock. No pool lock spans OnOpen. |
| Opening → Active | Only a successful OnOpen on a live endpoint can activate. A successful OnOpen followed by rejection still gets one OnClose on a tracked goroutine. |
| Active → Draining | Only normal TCP EOF with pending TaskPool messages. The reader finishes decoding the last bytes first. |
| Draining → Closing | Last message returns, the deadline expires, or explicit shutdown interrupts the wait. |
| Initializing / Opening / Active → Closing | Close or a reset request stops ordinary admissions. The first stop also owns timer removal, close hooks and reconnect scheduling. Other callers join the same `sync.Once`. |
| Closing → Closed | The startup failure path or the read loop owns terminal events and connection detach. OnOpen errors skip OnClose. Registered close hooks are independent of OnClose. |
| Closed → Resetting | Reset waits for startup and the read loop, registers any remaining transport cleanup, seals registration, then waits for the old generation. |
| Reset completion | Replace fields under packet, callback-list and session locks, in that order. The replacement is Detached. Public IsClosed still returns false after Reset. Only Active sessions can occupy a client pool slot. |

## Synchronization

- An atomic state load is a snapshot. A task that outlives its caller uses
  TryAcquire under the transition mutex and defers Release. That mutex never
  encloses user code, a wait or I/O. Writes from startup hooks remain supported.
- Read loops already own a registration. Before decoding buffered data they
  check for stop. A final read containing bytes and EOF still delivers complete
  frames. Reader replacement publishes one immutable interface snapshot.
- A packet waiting for the write lock must check the generation again before
  writing. Packet locking also fences reuse. A message callback admitted before
  close can overlap OnClose. Never wait for reset from a session callback.
- The timer worker checks stop after a potentially blocking ping. Timer callbacks
  and pool workers cannot acquire a replacement generation by following Session.
- Close admission and cleanup completion are separate. No cleanup producer may
  remain when Reset seals the generation. The lock order for detach is session
  then lifecycle. There is no lifecycle-to-session acquisition.

## Client reconnect ownership

A successful dial creates a candidate. OnOpen can still reject it. The
current reconnect pass owns the attempt until registerCandidate observes
an active session and transfers ownership under the client and session
locks. Before this point a close consumes the current attempt without
scheduling another pass. After admission the normal disconnect path
replenishes the pool, including when the peer closes immediately.

The distinction matters for [#193](https://github.com/AlexStocks/getty/issues/193).
Requeueing a failed OnOpen inside stop used to give the last failure a new
attempt budget. Independent disconnects can still signal the same worker.
A candidate already draining on peer EOF stays out of the pool and retains
its pending deliveries.

## Client pool capacity

A map entry can outlive an active connection. This makes the map size an
upper bound. If the map is smaller than the configured pool, a slot is
available even if some entries are stale. At capacity, scan the sessions
and prune inactive entries before deciding. Recheck under the insertion
lock after dialing. Failed attempts also prune so an unsuccessful refill
cannot leave stale entries indefinitely.

For a successful fill of N live sessions, both the pre-dial and admission
checks skip existing sessions while the map has space. The final check
inspects N entries. No separate active counter needs updating on Reset,
disconnect or FIN. Client.Close pins each live member before stopping it
and skips detached generations retained during a partial fill.

```sh
go test ./transport -run '^$' -bench '^BenchmarkPoolFillChecks$' -benchmem -cpu=4
```

## TCP half-close and TaskPool

A peer may finish writing a request and keep reading its reply. Previously the
reader could observe FIN and invoke OnClose before a queued worker even started
([#231](https://github.com/AlexStocks/getty/issues/231)). Two counts serve
different purposes.

- QueueMessage registers before submission. FinishMessage runs after the
  callback and read accounting. Normal EOF waits for this count to reach zero
  before OnClose. Only a nonempty drain creates a channel and a timer.
- TryAcquire pins a worker only once it starts. A pool can silently discard work,
  so a queue entry must never keep Reset waiting forever. Reset stops admission,
  interrupts the reader and waits for actual pins before replacing the generation.

SetWaitTime sets the drain limit (default three seconds) as well as socket
linger. Draining sessions leave the active pool and reject new ticks. They can
still write replies. Client.Close interrupts draining even after pool removal.
Session.Close, Reset or timeout abandon queued work. Running callbacks can then
overlap OnClose, and Reset still waits for them. Never wait inside a callback
for its own reset result. No ordering among workers is implied. Keep the task
pool alive until its session producers have stopped.

```sh
go test -race ./transport/... -run '^TestDrain' -count=20
go test ./benchmark -run '^$' -bench '^BenchmarkEchoPingPong$/^tcp-pool$/^1K$' -cpu=4 -benchmem
```

## Measuring changes

Run the same benchmark source on each revision. The initial harness in
`fc6ac02` runs on upstream `4a5dc7d` before extraction. The lifecycle method
called by EmptyStop changed from wait to Wait during extraction.

```sh
go test ./transport -run '^$' -bench 'BenchmarkContract|BenchmarkReaderReplacement' -benchmem -benchtime=120ms -count=6 -cpu=4
go test ./transport/internal/lifecycle -run '^$' -bench . -benchmem -cpu=1,4,8
go test -race ./transport/... ./util
```

Apple M1, darwin/arm64, Go 1.26.0. Six alternating runs, medians. These are
microbenchmarks. EmptyStop includes session allocation and callback completion.
Reader includes a test codec converting a byte slice to a string.

| Change | ns/op before → after | allocs/op before → after |
| --- | ---: | ---: |
| Atomic stop query, busy tick | 62.3 → 31.1 | 1 → 1 |
| Skip busy tick without closure | 32.0 → 29.6 | 1 → 0 |
| Direct synchronous dispatch | 94.2 → 61.8 | 1 → 0 |
| Join existing reconnect loop | 29.0 → 14.3 | 1 → 0 |
| Skip empty close hook worker | 1526.5 → 616.2 | 17 → 15 |
| Panic-safe attribute access | 95.4 → 92.0 | 0 → 0 |
| Reader snapshot, unsafe access → read lock | 34.0 → 43.9 | 2 → 2 |
| Reader snapshot, read lock → atomic publication (separate paired run) | 49.1 → 41.3 | 2 → 2 |
| Replace a non-nil Reader, lock → atomic publication | 21.9 → 33.3 | 0 → 1 |

The setter spends 16 B per non-nil replacement to avoid taking a read lock per
frame. Absolute timings vary across runs. Compare paired samples and include
end-to-end traffic before drawing throughput or tail-latency conclusions.

### Loopback check

Six alternating runs against 4a5dc7d, 1 KiB frames, 250 ms per sample, four
logical CPUs, before integrating #247. The median per-run P99 was 1.18 → 1.01 ms
for TCP and 1.37 → 1.07 ms for WebSocket. Allocations per round trip fell from
11 to 9 and 25 to 23 respectively. TCP with eight requests in flight measured
39.5 → 40.6 MB/s. Throughput varied substantially between runs. Treat these
numbers as a smoke test and repeat on dedicated hardware for release decisions.

```sh
go test ./benchmark -run '^$' -bench 'BenchmarkEchoPingPong/(tcp|ws)/^1K$|BenchmarkEchoPipeline/^inflight=8$/^1K$' -cpu=4 -benchmem -benchtime=250ms -count=6
```

### Integration with #247

Compared 72cafee with 2aac7a4 using the same 1 KiB echo cases at 500 ms,
six alternating runs each. TCP pipeline median throughput went from 55.4 to
58.9 MB/s. TCP ping-pong P99 went from 301 to 240 µs. WS P99 went from
261 to 499 µs, so we repeated just WS without concurrent tests.

Ten alternating pairs at 1 s per sample yielded WS throughput of 23.72 vs
23.42 MB/s, P99 of 122.35 vs 128.46 µs, and 25 vs 23 allocations per round
trip. The individual P99 values ranged from 108 to 556 µs on the baseline
and 111 to 276 µs on the branch. This does not establish a latency gain.
The repeatable result across these runs is two fewer allocations per exchange.
