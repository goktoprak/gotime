# GoTime

A local, personal-use TV show/episode tracker: one Go binary rendering
plain HTML, with everything it knows in a single SQLite file.

The server talks only to `api.themoviedb.org`. The pages load posters and
backdrops from `https://image.tmdb.org`, so that host sees your IP address and
which images you load.

## Running it

```bash
go run .
```

Then open http://localhost:3000.

The database is created at `./gotime.db` on first run. Three flags, all
with environment-variable equivalents:

| Flag    | Environment   | Default          |                                                            |
| ------- | ------------- | ---------------- | ---------------------------------------------------------- |
| `-db`   | `GOTIME_DB`   | `gotime.db`      | path to the SQLite database                                |
| `-bind` | `GOTIME_BIND` | `127.0.0.1:3000` | address to listen on; the Docker image sets `0.0.0.0:3000` |
| `-host` | `GOTIME_HOST` | none             | domain names to answer to, separated by commas             |

GoTime has no login. Anyone who can reach it can change or delete shows and
download the backup, which includes your TMDB key. That is why the default
address answers only the machine it runs on. To open it to every device on
your network, or to a proxy on another machine or in a container, set
`-bind`:

```bash
go run . -db /var/lib/gotime/gotime.db -bind 0.0.0.0:3000
```

If you open GoTime by a name, such as `tv.example.com` or `nas.local`, set
`-host` to that name. Without it every page answers with a 403. `localhost`
and plain IP addresses always work. This stops another website from pointing
its own name at your GoTime and reading or changing it through your browser.
For the same reason GoTime refuses to load inside a frame, so a home dashboard
can link to it but not embed it.

To build a single binary instead — the stylesheet, htmx and every template
are compiled into it, so there is nothing to deploy beside it:

```bash
go build -o gotime .
```

There is no cgo, no build step, and no Node. `go build` on any platform the
SQLite driver supports produces a working binary, including cross-compiled ones:

```bash
GOOS=linux GOARCH=arm64 go build -o gotime-pi .
```

## Behind a reverse proxy

The server speaks plain HTTP and terminates nothing — TLS belongs to the
proxy in front of it. It reads no `X-Forwarded-*` headers and builds no
absolute URLs, so there are two things to configure on this side: a `-bind`
address the proxy can reach, and `-host`, the domain name you open in the
browser. Every redirect it issues is a bare path.

`docker-compose.yml` assumes that shape: it joins an existing `proxy` network
and publishes no port, so Nginx Proxy Manager forwards to `gotime:3000` over
the docker network. Other containers on that network can reach it too.
Rename the network to match yours, set `GOTIME_HOST` to your domain name, and
uncomment the `ports:` block if you also want to reach it directly from the
host.

The proxy has to pass on the `Host` header the browser sent, as current
versions of Nginx Proxy Manager do by default. GoTime checks it against
`-host`. If you open the proxy over plain HTTP, the port has to be included
too: GoTime then compares the header with the browser's `Origin` to refuse
forms sent by other sites, and a mismatch makes every action fail with a 403.

GoTime has no login, so the password is the proxy's job. Set one up before
the app is reachable from the internet (in Nginx Proxy Manager, that is an
Access List), or anyone who finds the address can delete shows and download
the backup with your TMDB key in it.

One request is long: **Refresh All** re-reads every tracked show from TMDB in
a single POST. Most shows take one request and GoTime sends at most 40 a
second, so 261 shows take at least 7 seconds — the client holds the
connection open throughout, so it has to fit inside the proxy's read timeout
(Nginx Proxy Manager's default is 90 seconds). If your library is large enough
to approach that, raise `proxy_read_timeout` in the proxy host's Advanced tab.
The rate the app fetches at is deliberate and explained in [tmdb.go](tmdb.go);
refreshing faster would mean TMDB refusing requests.

```bash
docker compose up -d
```

The database lives on the `gotime_data` volume at `/data/gotime.db`. To
start from a database you already have, copy it in before the first start by
running this instead:

```bash
docker compose create
docker compose cp gotime.db gotime:/data/gotime.db
docker compose up -d
```

## First run

Open the app, go to **Settings**, and paste in a free TMDB API key
(https://www.themoviedb.org/settings/api). It's stored in the `settings`
table in the database.

Then use **Add Show** and enter a TMDB TV show ID — the number in a show's
URL on themoviedb.org, e.g. `1399` for
`themoviedb.org/tv/1399-game-of-thrones`. That pulls in the show, all
seasons, and all episodes.

## How categories work

- **Watch List** — show added, nothing marked watched yet
- **Watching** — at least one episode watched, but not all of them
- **Ongoing** — every currently-known episode watched, and TMDB reports the
  show is still airing/in production/planned
- **Finished** — every currently-known episode watched, and TMDB reports the
  show has ended or been canceled

**Mark season watched** and **Mark All Watched** ask first, because nothing
unmarks that many episodes at once. They skip episodes whose air date is still
to come, so a show in the middle of a season stays in `Watching`. An episode
with no air date counts as still to come while the show is running, and as
aired once the show has ended. You can still tick any single episode yourself.

If a show is `Ongoing` or `Finished` and you hit **Refresh Metadata** and
TMDB has added episodes since you last checked, it drops back to `Watching`
automatically, since not everything is watched anymore.

A refresh also removes seasons and episodes TMDB has _stopped_ reporting,
except the episodes you marked watched: TMDB is edited by its users, so a season
can disappear and come back, and a deleted mark can't be recovered. A kept
episode never holds a show back, since it counts as watched. To get rid of one,
untick it and refresh again. A refresh that comes back with no seasons at all is treated as a bad
answer and removes nothing, while a season TMDB lists with no episodes yet is
honoured as the real state it is. If TMDB counts episodes for a season but its
page is missing or lists none, the refresh fails and nothing is changed.

**Specials** (TMDB season 0) are excluded from these rules entirely. They're
stored, shown, and individually checkable, but whether they're watched has no
bearing on the category — a show with every regular episode watched counts as
Ongoing or Finished even with unwatched specials.

Nothing refreshes automatically. Episode and season data is only re-pulled
when you click **Refresh Metadata** on a show, use **Refresh All Shows** in
Settings, or add a show for the first time.

## Backing up your data

The database — TMDB key, shows, and all watched progress — is a single SQLite
file. Settings → **Download Backup** streams a consistent snapshot taken with
`VACUUM INTO`, so it's safe even with uncheckpointed WAL writes.

To put a backup back, stop GoTime and replace all three of its files, not just
the main one:

```bash
rm -f gotime.db gotime.db-wal gotime.db-shm
install -m 600 gotime-backup-20261226-225900.db gotime.db
```

Copying a backup over `gotime.db` while GoTime is running, or after it was
killed, can corrupt it: SQLite mixes in the recent writes it keeps in
`gotime.db-wal`.

With Docker, rename the backup to `gotime.db` and run `docker compose down -v`,
which **erases the current data**. Then copy the backup in with the last three
commands under [Behind a reverse proxy](#behind-a-reverse-proxy).

## Resetting data

Delete `gotime.db` (and any `gotime.db-shm` / `gotime.db-wal` files
beside it) and restart. A fresh empty database is created on boot.

---

# Development

```bash
go test ./...
```

The tests cover the category, aired and refresh rules on plain values, the
store's mutations against a real SQLite file, the TMDB client and the add and
refresh steps against a fake TMDB, every page and htmx fragment over `httptest`,
and the schema compatibility described below.

## Project layout

```
gotime/
├── main.go            -- flags, routes, server, shutdown
├── db.go              -- opening the database; schema and migrations
├── model.go           -- the domain types; the category, aired and refresh rules
├── store.go           -- every query; nothing here knows about HTTP or TMDB
├── tmdb.go            -- the TMDB client
├── tracking.go        -- adding and refreshing shows: TMDB first, then the store
├── handlers.go        -- one handler per route
├── render.go          -- template loading, fragments, flash messages
├── templates/
│   ├── layout.html    -- the page shell every page fills in
│   ├── fragments.html -- the pieces htmx swaps on their own
│   └── *.html         -- one file per page
└── static/
    ├── style.css      -- hand-written, no framework
    ├── archivo*.woff2 -- the typeface, with its licence beside it
    └── htmx.min.js    -- vendored, not fetched from a CDN
```

## Notes on the design

**The schema is one idempotent script.** `db.go` holds the whole database
as `CREATE TABLE IF NOT EXISTS` statements, so first run and every restart
after it take the same code path and there is no migration ordering to get
wrong. `TestReopeningADatabaseKeepsEverything` runs it back over a database
that already has data and checks that nothing was disturbed.

**HTML is the API.** There is no JSON API and no client-side router: every
page is rendered server-side and every mutation is a POST that answers with a
redirect or an HTML fragment. The `Show`, `Season` and `Episode` types never
have to cross a wire, so they're just Go structs.

**htmx does exactly one job.** Ticking episodes off is the one interaction
where a full page reload would be intolerable, so the three mark-watched
actions answer with the fragments they changed — every season they touched,
each one's progress line and episode list, plus the show's category tab —
marked `hx-swap-oob`. A single tick leaves the episode list out: the browser
already shows that box correctly, and replacing it would lose a quick second
click and the keyboard focus. Everything else (refresh, delete, add,
settings) is a plain form. With JavaScript switched off, the two mark-watched
buttons don't ask first, and fall back to a redirect and a full re-render, which
lands on the same state. The checkbox for a single episode needs JavaScript:
without it, ticking saves nothing.

**The page takes its colour from its shelf.** Each category has one colour, and
the stylesheet reads it off the open tab with `:has()`. The next unwatched
episode is found the same way, as the first box that isn't ticked. That is why
a tick moves the highlight on, and finishing a show recolours the page, without
a script. Light or dark follows the system's setting.

**The stylesheet's address carries a number.** Browsers keep static files for an
hour, so raise the `?v=` in `layout.html` when a release changes the markup and
`style.css` together.

**Seasons are `<details>` elements.** The one with the next unwatched episode
starts open. After that, opening and closing a season is the browser's job,
which is why an htmx swap of a season's contents doesn't disturb which panels
are open. The "Mark season watched" button sits _over_ the header rather than
inside it, so clicking it can't also collapse the season.

**The client never decides a category.** Same as the original: the rules
exclude specials and depend on the raw TMDB production status, so they live
in one place — `deriveCategory` in `model.go`, called only from `changeShow` in
`store.go`. Every add, refresh and mark goes through `changeShow`, which saves
the category inside the same transaction.

**One connection to SQLite.** This is a single-user app whose writes are all
short, and a pool of one means a write can never meet "database is locked"
from another request mid-transaction.
