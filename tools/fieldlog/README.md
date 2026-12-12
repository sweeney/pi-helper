# fieldlog

Tools for collecting and reading wifi diagnostics from deployed Pis. They run on
your own machine and reach the Pis over SSH; nothing on a Pi is changed.

| Tool | What it does |
|---|---|
| `fieldlog.py` | The collector. Polls each Pi every `--interval` seconds (default 30) and appends `snapshots.jsonl` (reachability, link level, BSSID, scan list, counters, the radio's station counters from `iw station dump`, pi-helper env), `journal.jsonl` (every journal entry since the last poll) and `events.jsonl` (wifi events derived from them). Notable events are also printed, one line each. |
| `radiolog.sh` | Runs a small logger on the Pi itself: one line every 2 s with the radio's counters (`tx failed`, packets, bytes, rates, signal), association, TCP retransmits, and a small and a full-size ping to the gateway. It keeps recording while SSH from outside can't get through, so a stall can be timed to the second. `start`, `stop`, `status`, `fetch` (resumes; analyse on the Pi if bulk copies keep stalling), `--check` takes one sample and changes nothing. It stops itself after `--hours` (default 24) or `--max-mb` (default 50); nothing survives a reboot. |
| `summarize.py` | Markdown summary of the last `--minutes` (default 60) per host: disconnects by reason and BSSID, WRONG_KEY / no-secrets counts, pi-helper and watchdog actions, retry-drop rate, and wifi-down spans. `--by-ap` adds a table of the frames each Pi gave up per `--bucket` minutes (default 10), with the AP(s) it was on; `--names` labels APs, as for `apcount.py`. |
| `watch.py` | Prints a line when a host has had no successful poll for over `--stall-min` minutes (default 15), when that ends, and when its drop rate crosses into HIGH (`--high`, default 30/min) or back to LOW (`--low`, default 10/min). Silent otherwise, so a loop or monitor can turn each line into an alert; `--every S` repeats it. |
| `apcount.py` | Per-AP handshake health (associations, reason 15/34 disconnects, lost msg 4s) for a time window, for before/after comparisons of an AP change. |
| `scrub.py` | Turns a raw `journal.jsonl` into a fixture safe for this public repo (see below). |

## Requirements

- A macOS or Linux host (`fieldlog.py` builds `ping` arguments for each and refuses others).
- Python 3.9 or later, standard library only.
- Non-interactive SSH to each Pi (key in the agent, `BatchMode=yes`), with
  permission to read the journal (`journalctl`), `nmcli` and `vcgencmd`.

## Usage

```sh
# Check each Pi answers, without writing anything:
python3 tools/fieldlog/fieldlog.py --check pi-a pi-b=pi@192.0.2.10

# Collect until stopped (Ctrl-C or SIGTERM), polling every 30 s:
python3 tools/fieldlog/fieldlog.py --interval 30 pi-a pi-b=pi@192.0.2.10

# One poll, written like any other, then exit (e.g. from cron):
python3 tools/fieldlog/fieldlog.py --once pi-a pi-b=pi@192.0.2.10

# Summarise the last two hours; compare APs over a window:
python3 tools/fieldlog/summarize.py --minutes 120
python3 tools/fieldlog/summarize.py --minutes 120 --by-ap --names field-data/names.json

# Alert on long stalls and drop-rate changes, checking every minute:
python3 tools/fieldlog/watch.py --every 60 pi-a pi-b
python3 tools/fieldlog/apcount.py --from 2026-01-01T08:00 --to 2026-01-01T10:00 --names field-data/names.json
```

Lines printed by `fieldlog.py` and `watch.py` start with the local date and
time, so a log that runs past midnight can't be misread.

The radio keeps a separate set of counters for each AP it has joined, so after
a roam away and back a counter picks up where that AP left off. The tools
difference counters per BSSID; reading one as a single series would turn
every roam back into thousands of "lost" frames.

A host is `NAME` or `NAME=SSH_TARGET`. `NAME` becomes a directory, so it is
limited to letters, digits, `.`, `_` and `-`. A `user@` in the target is used
for ssh only; pings and the raw SSH-banner probe go to the host part.

## Where the data goes

Everything is written under `field-data/` at the repo root (`--out` / `--dir`
to change it), as `field-data/<NAME>/<date>/*.jsonl`. That directory is
gitignored because it holds real identifiers: MACs, IPs, SSIDs, host names,
dates. Keep anything else holding them there too, such as the `--names` file
for `apcount.py`.

## Making a fixture

1. Pick the stretch of a raw journal that shows the behaviour, and scrub it:

   ```sh
   python3 tools/fieldlog/scrub.py --ssid 'My SSID' --host pi-a \
       --since-msg 'Trying to associate' --until-msg 'reason=15' \
       field-data/pi-a/2026-01-01/journal.jsonl > testdata/field/new-case.jsonl
   ```

   Pass every SSID, NM connection name and host name involved. The scrubber
   maps MACs, IPs (v4 and v6), dates, UUIDs, Tailscale names and the
   regulatory country to placeholders, and exits non-zero, writing nothing, if
   anything MAC-, IP- or date-shaped survives.

2. Read the whole output before committing it. The self-check cannot know
   your network or room names, or a stray name in free text.

3. Describe it in `testdata/field/README.md`.

After changing the scrubber's rules, re-apply them to the committed fixtures
with `scrub.py --rescrub FIXTURE.jsonl > /tmp/x.jsonl` (not onto the input
itself), check the diff, then move it into place.

## Tests

```sh
python3 -m unittest discover -s tools/fieldlog
```

The tests use only the committed, scrubbed fixtures and stubs; they contact no
hosts. After changing `internal/daemon/testdata/stranded-after-failed-recovery.jsonl`,
also run `go test ./internal/daemon/`, which replays it.
