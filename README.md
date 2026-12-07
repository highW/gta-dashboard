# The Blacklist Network: roleplay server dashboard

A web dashboard for GTA-style roleplay communities: live players, arrests,
warrants, an audit trail, and role-based access. Work in progress.

```
gta-dashboard/      frontend: React + TypeScript + Vite + Tailwind CSS 3
server/             backend: Go API (MySQL + Redis)
server/lb/          small load balancer in front of two API instances
server/cmd/         tools: ingestkey (game-server keys), simulator (fake game server)
server/migrations/  SQL change history
docker/             files used by the containers (MySQL setup, smoke test)
compose.yaml        the whole stack in containers
compose.dev.yaml    only MySQL and Redis, for coding
```

## Run everything with Docker

You need only Docker (Docker Desktop on Windows and macOS).

```
copy .env.example .env      # then fill it in: two MySQL passwords and at least ADMIN_KEY
docker compose up -d --build
```

Open http://localhost:8000 and sign in with your `ADMIN_KEY`. The first start
takes a minute or two: images are built and MySQL creates its tables and the
app's limited database user. A fresh database gets a few demo players.

```
browser ──► web (nginx) ──► lb ──┬──► api-1 ──┬──► mysql
                                 └──► api-2 ──┴──► redis
```

Only `web` is reachable from outside. The others talk over a private Docker
network and find each other by service name (`mysql`, `redis`, `lb`...).
MySQL and Redis keep their data in Docker volumes, so `docker compose down`
and `up` keep everything; `docker compose down -v` deletes it.

After changing code: `docker compose up -d --build` again. Useful while it
runs: `docker compose ps`, `docker compose logs -f api-1`.

To sign in with Discord, fill in `DISCORD_*` in `.env` and register
`<PUBLIC_URL>/api/auth/discord/callback` as a redirect in the Discord
developer portal.

## Run it locally

You need Docker, Go and Node 22.

**1. Database and cache**

```
copy .env.example .env      # in the repository root: the two MySQL passwords
docker compose -f compose.dev.yaml up -d
```

This starts only MySQL and Redis, reachable on `localhost` from this machine.

**2. Backend**

```
cd server
copy .env.example .env      # then fill it in (see below)
go run .
```

If Windows refuses port 8080 ("forbidden by its access permissions"), pick
another one: `$env:PORT="18080"` before `go run .`.

Edit `server/.env`:

- `MYSQL_DSN`: `dashboard_app:<MYSQL_APP_PASSWORD from the root .env>@tcp(localhost:3306)/dashboard`
- at least one way to sign in: an API key such as `ADMIN_KEY` (use 24+ random
  characters), or Discord login (`DISCORD_*` and `BOOTSTRAP_ADMIN_DISCORD_ID`).
  A key you leave empty switches that role off.
- optional: `REDIS_URL` when Redis runs on another machine, and
  `TRUSTED_PROXIES` when the load balancer does (both are explained in
  `.env.example`).

There are no built-in default keys or passwords. Never commit `.env`.

Already have a database from an earlier version? A new database needs nothing
extra, but an existing one has to be brought up to date with the newer files
in `server/migrations/`, in order. Each file's header says what it does and
how to run it safely.

**3. Frontend**

```
cd gta-dashboard
copy .env.example .env      # VITE_API_URL=http://localhost:8080/api  (match your backend port)
npm install
npm run dev
```

Open http://localhost:5173 and sign in with your API key. You can skip the load
balancer locally and point `VITE_API_URL` straight at one backend.

## Checks before you push

```
cd gta-dashboard && npx tsc --noEmit -p tsconfig.app.json && npm test && npm run build
cd server && go vet ./... && go test -count=1 ./...
```

The Go tests need a MySQL database whose name ends in `_test` (they drop every
table in it) and Redis running:

```
$env:TEST_MYSQL_DSN='root:your-password@tcp(localhost:3306)/dashboard_test'
```

Without that variable the database tests are skipped. CI runs all of this on
every push.

## For designers: where the look lives

- **Colors and surfaces:** CSS variables at the top of
  `gta-dashboard/src/index.css` (`--bg-page`, `--bg-surface`, `--border-color`,
  `--text-primary`, `--accent`, ...). The `.light` block overrides them for
  light mode. Change a variable and the whole app follows.
- **Layout:** `src/layout/AppShell.tsx` (sidebar and top bar).
- **Pages:** `src/pages/` (Command Center, Police, Members, Landing) and
  `src/components/Login.tsx`.
- **Sidebar and Command Center cards:** one list in `src/config/nav.ts`.
- **Icons:** `lucide-react` outline icons.
- **Tailwind is version 3** (config in `tailwind.config.js`). Don't upgrade it
  to 4 without asking; the setup is different.

Please leave alone: `src/context/AuthContext.tsx`, `src/services/*`, and the
`can("...")` permission checks. They mirror rules the server enforces.

**Branding:** don't add Rockstar Games / Take-Two logos, key art or Grand Theft
Auto marks to this repository. Use original artwork only.

## Roles

| Role | Can do |
|---|---|
| viewer | read players, arrests, warrants, stats, game events, the dispatch board |
| police | viewer + log arrests, request warrants, add notes to calls, work a unit (My unit page) |
| supervisor | police + void a record made in error, read the audit log, run dispatch; answers supervisor requests |
| dispatcher | viewer + run dispatch (calls, units, statuses), add notes to calls |
| prosecutor | viewer + decide arrests (convicted / released), request warrants |
| judge | viewer + approve or deny warrant requests, issue and clear warrants |
| admin | everything, including members and deleting players |

A warrant moves through `requested → active → cleared`, or `requested →
denied`. A judge's own warrant starts as active. Arrests start as `pending`
until a prosecutor decides them; a voided arrest stays on record and never
changes again. Judges and prosecutors work from the **Judicial** page.

Roles are enforced on the server for every request; hiding a button in the UI
is only a convenience. People who sign in with Discord get no role until an
admin grants one on the Members page.

## Game servers: sending events to the dashboard

A game server (FiveM today, GTA 6 later) reports what happens in game to
`POST /api/ingest/events`: 911 calls, reported crimes, and a heartbeat.
Dashboard users read them back from `GET /api/game-events`.

**1. Turn it on.** Put a master key in `server/.env` (or the root `.env` for
Docker Compose), the same on every API instance:

```
INGEST_MASTER_KEY=<openssl rand -hex 32>
```

Existing database? Run `server/migrations/006_game_events.sql` first.

**2. Get the server's key** (from the `server` folder):

```
go run ./cmd/ingestkey -server 1           # prints server 1's key
go run ./cmd/ingestkey -server 1 -rotate   # new key; the old one stops working at once
go run ./cmd/ingestkey -server 1 -version 1   # Docker Compose: no database access needed
```

Under Docker Compose the database isn't reachable from your PC, so pass the
server's key version with `-version` (1 until you rotate). The master key in
`server/.env` must be the same as in the root `.env`.

The key goes into the game server's config, never into a repository. It is
not stored anywhere: the API derives it from the master key each time, so a
database leak doesn't leak keys. Changing `INGEST_MASTER_KEY` changes every
server's key.

**3. Sign every request.** Three headers:

```
X-Server-Id: 1
X-Timestamp: <Unix seconds>
X-Signature: v1=<hex HMAC-SHA256(key, "<server id>.<timestamp>.<body>")>
```

Sign the exact bytes you send. The timestamp must be within 5 minutes of the
API's clock, so keep the game server's clock synced. Full details:
`server/ingestsig/ingestsig.go`.

**Events** (JSON, one per request, at most 16 KiB, unknown fields refused):

```json
{ "eventId": "srv1-000123", "type": "call_911",
  "location": { "x": 215.5, "y": -810.2, "z": 30.7, "street": "Dale Mabry Hwy", "area": "South Tampa" },
  "caller": { "name": "Maria Lopez", "playerId": 42 },
  "message": "Shots fired near the gas station" }

{ "eventId": "srv1-000124", "type": "crime_reported",
  "location": { "x": 1, "y": 2, "z": 3 },
  "crime": "robbery", "details": "Two suspects, black sedan" }

{ "eventId": "srv1-000125", "type": "heartbeat" }
```

- `eventId`: 8-64 characters (letters, digits, `. _ : -`), unique per server.
  Resending the same event is safe: it is stored once and answered
  `200 {"status":"duplicate"}`. Reusing an id for a different event is `409`.
- `crime`: `shots_fired`, `robbery`, `assault`, `vehicle_theft`, `burglary`,
  `pursuit` or `other`.
- `occurredAt` (optional, RFC 3339): when it happened, up to 24 hours back,
  for events the game server queued while offline.
- Text fields refuse control and text-direction characters.

Answers: `201` accepted, `200` duplicate or heartbeat, `400` invalid event,
`401` bad signature or clock, `403` server not active, `409` eventId reused,
`413` too big, `429` slow down (see `Retry-After`), `503` ingest is off.

**Test without a game: the simulator.** It signs and sends events exactly
like a game server would:

```
go run ./cmd/simulator -server 1 -key <key>                   # realistic calls and crimes until Ctrl+C
go run ./cmd/simulator -server 1 -key <key> -rate 5 -count 50
go run ./cmd/simulator -server 1 -key <key> -mode attack      # security self-test, exit code 1 on failure
```

`-url` defaults to the load balancer (`http://localhost:9000`); use
`http://localhost:8000` under Docker Compose. Attack mode sends forged,
replayed, stale, oversized and malformed requests plus a flood, and checks
each is refused with the right answer.

## Dispatch

Every `call_911` and `crime_reported` event from the game opens a **call**
on the dispatch board (the ingest answer includes its `callId`). Dispatchers
can also open calls by hand. A call moves:

```
pending ──assign a unit──► dispatched ──► en_route ──► on_scene ──► closed
   │  ◄──last unit removed──┘                  └──► cancelled (before on scene)
   └──► closed / cancelled
```

- **Units** (`1-ADAM-12`) are created by dispatch. A unit is on at most one
  call, and its status follows the call; off a call it is `available`,
  `busy` or `off_duty`, and only an available unit can be assigned.
- **Closing** needs a disposition: `report_taken`, `arrest_made`,
  `citation_issued`, `no_action`, `unfounded`, `referred` or `other`.
  Closed and cancelled calls never change again (notes can still be added).
- **Two dispatchers at once:** a change names the call's `version`; if
  someone changed the call in between, it is refused with `409` instead of
  overwriting their change. Reload and try again.
- **Timeline:** every change is logged on the call with who made it.
- **Priority:** 1 urgent to 3 routine; from the game, shots fired, robbery,
  assault and pursuit start at 1.

| Endpoint | Who | What |
|---|---|---|
| `GET /api/calls?status=active\|closed\|all\|<status>` | everyone | the board, newest first (`limit`, `before_id`) |
| `GET /api/calls/{id}` | everyone | one call with its timeline |
| `POST /api/calls` | dispatch | open a call: `nature`, `summary`, optional `priority`, `callerName`, `location` |
| `PATCH /api/calls/{id}` | dispatch | `version` plus `status` and/or `priority` (+ `disposition` to close) |
| `POST /api/calls/{id}/units` | dispatch | `{"unitId": n}` |
| `DELETE /api/calls/{id}/units/{unitId}` | dispatch | take a unit off |
| `POST /api/calls/{id}/notes` | police, dispatch | `{"text": "..."}` |
| `GET /api/units` · `POST /api/units` | everyone · dispatch | list · create `{"callsign": "1-ADAM-12"}` |
| `PATCH /api/units/{id}` · `DELETE` | dispatch | `available` / `busy` / `off_duty`, or remove (off a call only) |

"dispatch" = dispatcher, supervisor, admin. Existing database? Run
`server/migrations/007_dispatch.sql` (after 006).

### The Dispatch page

`/dispatch` in the dashboard (everyone who can read calls sees it; only
dispatch roles get the buttons):

- **Board:** open calls, most urgent first; calls nobody is handling yet
  above ones already worked. New calls are outlined and marked NEW, with an
  optional sound for priority 1 (off by default; browsers only allow sound
  after a click).
- **Call drawer:** click a call to assign or remove units, move its status,
  change priority, close it with a disposition, add notes, and read the
  timeline.
- **Units:** add units by callsign, set them available / busy / off duty,
  jump to the call a unit is on.

**Live updates.** The page keeps `GET /api/stream/dispatch` open
(Server-Sent Events). Every change, from the game or from another
dispatcher, sends a small notice and the page reloads what changed (at most
once a second, so a burst of game events can't hit the rate limit). The
notice carries no data, only "something changed", so the stream can't show
anything the normal endpoints wouldn't. Both API instances get every notice
through Redis pub/sub, whichever one a browser is connected to.

- The header shows **Live**, or **Reconnecting…** while the connection is
  down; the board then refreshes every 15 seconds until it is back.
- Each stream lasts at most 5 minutes, then the browser reconnects, so a
  removed role stops hearing notices soon. A heartbeat every 20 seconds keeps
  proxies from closing quiet streams (nginx waits 45s).
- Limits: 10 streams per address, 1000 per API instance.
- The load balancer and API lift their write timeouts only for
  `/api/stream/` (each write still has its own deadline).

**Map view.** The List / Map switch above the board shows active calls on a
mock city map (original drawing, no map tiles or game art) at the x/y the
game sends, colored by priority; urgent backup rings. Click a marker to open
the call. Calls without coordinates are listed under the map. The area shown
is `MAP_BOUNDS` in `gta-dashboard/src/pages/dispatch/dispatchLogic.ts`; for a
real server, set it to your play area and redraw `CityMap.tsx`.

**Rate limit note:** the dashboard allows 5 requests per second per
address. Several dispatchers behind one connection (an office, a shared
home network) share that allowance. The page is careful with requests,
but if a whole dispatch room works from one address, raise
`rateLimitPerSecond` / `rateLimitBurst` in `server/ratelimit.go`.

## Crews: officers in units (My unit page)

Officers work the street from **My unit** (`/patrol`). It needs a Discord
sign-in, because an API key isn't a person and can't be on a crew. Police,
supervisors and admins can use it.

- **Sign on / off:** pick a unit and join its crew (up to 4 officers, one
  unit each). The first officer on board puts an off-duty unit on duty; the
  last one off takes it off duty. The last officer can't sign off while the
  unit is on a call.
- **Own status:** off a call, available or busy. On a call, each unit has
  its own progress (dispatched → en route → on scene, forward only), so
  backup can be en route while the first unit is on scene. The call always
  shows its furthest unit's status.
- **Respond:** an available unit can join any open call on its own
  (self-dispatch); the timeline says "responding".
- **Clear:** leave the call. The last unit closes it, with a disposition.
- **Requests:** *Request backup*, *Officer needs assistance* (urgent: the
  call goes to priority 1 and the board alerts), *Request supervisor*. Backup
  is answered when another unit joins; a supervisor request when a unit with
  a supervisor on its crew joins. Dispatch can also mark either handled.
  Requests end with the call.

Dispatch sees crews on the units panel and call cards, request badges on the
board, and an alert (sound, if turned on) for every request.

| Endpoint | What |
|---|---|
| `GET /api/me/unit` | my unit (with crew) and its call |
| `POST /api/me/unit` · `DELETE` | sign on `{"unitId": n}` · sign off |
| `POST /api/me/unit/status` | `available` / `busy` off a call; `en_route` / `on_scene` on one |
| `POST /api/me/unit/respond` | `{"callId": n}` |
| `POST /api/me/unit/clear` | leave the call; the last unit sends `{"disposition": "..."}` |
| `POST /api/me/unit/request` | `{"kind": "backup" \| "backup_urgent" \| "supervisor"}` |
| `DELETE /api/calls/{id}/requests/{backup\|supervisor}` | dispatch: mark handled |

Existing database? Run `server/migrations/008_crews.sql` (after 007).
