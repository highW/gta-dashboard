-- schema.sql: full multi-tenant schema for FRESH installs and tests.
-- Existing databases are upgraded with the files in migrations/ (001 to 008);
-- every statement here is IF NOT EXISTS / INSERT IGNORE, so running it on
-- an already-migrated database changes nothing.
--
-- server_id has no DEFAULT here on purpose: a query that forgets it fails
-- loudly instead of silently landing in server 1.
--
-- Dates and times: audit_log.timestamp and players.last_seen are written by
-- the API as UTC (UTC_TIMESTAMP()), whatever time zone the database runs in.
-- The created_at / updated_at / last_login_at columns use the database's own
-- clock, which is UTC in the stock MySQL container. DATE columns hold a plain
-- calendar day.

CREATE TABLE IF NOT EXISTS servers (
  id                  INT AUTO_INCREMENT PRIMARY KEY,
  name                VARCHAR(100) NOT NULL,
  slug                VARCHAR(50)  NOT NULL,
  status              VARCHAR(20)  NOT NULL DEFAULT 'pending',
  api_key_hash        CHAR(64)     NULL,
  api_key_created_at  DATETIME     NULL,
  ingest_key_version  INT          NOT NULL DEFAULT 1,
  last_heartbeat_at   DATETIME     NULL,
  created_at          DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at          DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP
                                   ON UPDATE CURRENT_TIMESTAMP,
  UNIQUE KEY uq_servers_slug (slug),
  UNIQUE KEY uq_servers_api_key_hash (api_key_hash)
) ENGINE=InnoDB;

INSERT IGNORE INTO servers (id, name, slug, status)
VALUES (1, 'Default community', 'default', 'active');

CREATE TABLE IF NOT EXISTS players (
  id             INT AUTO_INCREMENT PRIMARY KEY,
  server_id      INT NOT NULL,
  name           VARCHAR(255) NOT NULL,
  ping           INT NOT NULL,
  status         VARCHAR(255) NOT NULL,
  playtime_hours INT NOT NULL,
  vehicle        VARCHAR(255) NOT NULL,
  last_seen      DATETIME NULL,          -- UTC; NULL = never seen
  UNIQUE KEY uq_players_id_server (id, server_id),
  KEY idx_players_server_name (server_id, name),
  CONSTRAINT fk_players_server FOREIGN KEY (server_id) REFERENCES servers(id)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS arrests (
  id        INT AUTO_INCREMENT PRIMARY KEY,
  server_id INT NOT NULL,
  player_id INT NOT NULL,
  charge    VARCHAR(255) NOT NULL,
  officer   VARCHAR(255) NOT NULL,
  date      DATE NULL,                   -- the API always sets it; NULL only for
                                         -- old rows whose text date was unreadable
  status    VARCHAR(255) NOT NULL,
  KEY idx_arrests_server (server_id),
  KEY idx_arrests_player_server (player_id, server_id),
  CONSTRAINT fk_arrests_player FOREIGN KEY (player_id, server_id) REFERENCES players(id, server_id),
  CONSTRAINT fk_arrests_server FOREIGN KEY (server_id) REFERENCES servers(id)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS warrants (
  id          INT AUTO_INCREMENT PRIMARY KEY,
  server_id   INT NOT NULL,
  player_id   INT NOT NULL,
  reason      VARCHAR(255) NOT NULL,
  issued_by   VARCHAR(255) NOT NULL,
  date_issued DATE NULL,                 -- same rule as arrests.date
  -- requested -> active (a judge approved it) or denied; active -> cleared.
  -- A warrant a judge issues directly starts as active.
  status        VARCHAR(20) NOT NULL,
  -- Derived from status, never written: kept so "active warrants" stays a
  -- simple, indexed question.
  active        TINYINT(1) AS (status = 'active') STORED NOT NULL,
  decided_by    VARCHAR(255) NULL,       -- the account that approved or denied it
  decided_at    DATETIME NULL,           -- UTC
  decision_note VARCHAR(500) NULL,
  KEY idx_warrants_server_active (server_id, active),
  KEY idx_warrants_server_status (server_id, status),
  KEY idx_warrants_player_server (player_id, server_id),
  CONSTRAINT fk_warrants_player FOREIGN KEY (player_id, server_id) REFERENCES players(id, server_id),
  CONSTRAINT fk_warrants_server FOREIGN KEY (server_id) REFERENCES servers(id)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS audit_log (
  id        INT AUTO_INCREMENT PRIMARY KEY,
  server_id INT NOT NULL,
  timestamp DATETIME NOT NULL,           -- UTC
  role      VARCHAR(255) NOT NULL,
  actor     VARCHAR(100) NOT NULL DEFAULT '',
  method    VARCHAR(255) NOT NULL,
  path      VARCHAR(255) NOT NULL,
  ip        VARCHAR(255) NOT NULL,
  KEY idx_audit_server_id (server_id, id),
  CONSTRAINT fk_audit_server FOREIGN KEY (server_id) REFERENCES servers(id)
) ENGINE=InnoDB;

-- Accounts: who someone is (users) and what they may do on each server
-- (memberships). A Discord sign-in creates a user with NO membership;
-- a staff member grants a role afterwards.
CREATE TABLE IF NOT EXISTS users (
  id            INT AUTO_INCREMENT PRIMARY KEY,
  discord_id    VARCHAR(32)  NOT NULL,
  username      VARCHAR(100) NOT NULL,
  display_name  VARCHAR(100) NOT NULL,
  created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  last_login_at DATETIME NULL,
  UNIQUE KEY uq_users_discord_id (discord_id)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS memberships (
  id         INT AUTO_INCREMENT PRIMARY KEY,
  user_id    INT NOT NULL,
  server_id  INT NOT NULL,
  role       VARCHAR(32) NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  UNIQUE KEY uq_memberships_user_server (user_id, server_id),
  KEY idx_memberships_server (server_id),
  CONSTRAINT fk_memberships_user   FOREIGN KEY (user_id)   REFERENCES users(id) ON DELETE CASCADE,
  CONSTRAINT fk_memberships_server FOREIGN KEY (server_id) REFERENCES servers(id)
) ENGINE=InnoDB;

-- Events sent by game servers to POST /api/ingest/events (see ingest.go).
-- (server_id, event_id) is unique: a resent event is stored once.
CREATE TABLE IF NOT EXISTS game_events (
  id           BIGINT AUTO_INCREMENT PRIMARY KEY,
  server_id    INT NOT NULL,
  event_id     VARCHAR(64) NOT NULL,      -- chosen by the game server
  type         VARCHAR(32) NOT NULL,      -- call_911, crime_reported
  occurred_at  DATETIME NOT NULL,         -- UTC, as the game server reported it
  received_at  DATETIME NOT NULL,         -- UTC, when the API accepted it
  payload_sha256 CHAR(64) NOT NULL,       -- tells a resend from a different event with the same id
  payload      JSON NOT NULL,             -- the event as validated, not the raw text
  source_ip    VARCHAR(64) NOT NULL,
  UNIQUE KEY uq_game_events_server_event (server_id, event_id),
  UNIQUE KEY uq_game_events_id_server (id, server_id),
  KEY idx_game_events_server_id (server_id, id),
  KEY idx_game_events_server_type (server_id, type, id),
  CONSTRAINT fk_game_events_server FOREIGN KEY (server_id) REFERENCES servers(id)
) ENGINE=InnoDB;

-- Dispatch (CAD): calls for service, the units that answer them, and each
-- call's timeline. See dispatch.go for the rules.
--
-- A call moves pending -> dispatched -> en_route -> on_scene -> closed, and
-- can be cancelled before it is on scene. closed and cancelled are final.
CREATE TABLE IF NOT EXISTS calls (
  id            BIGINT AUTO_INCREMENT PRIMARY KEY,
  server_id     INT NOT NULL,
  source        VARCHAR(16) NOT NULL,     -- game (from a game event) or manual (a dispatcher)
  game_event_id BIGINT NULL,              -- the event that created it; one call per event
  nature        VARCHAR(32) NOT NULL,     -- call_911, shots_fired, robbery, traffic_stop...
  priority      TINYINT NOT NULL,         -- 1 (urgent) to 3 (routine)
  status        VARCHAR(16) NOT NULL,
  summary       VARCHAR(500) NOT NULL,
  caller_name   VARCHAR(100) NULL,
  street        VARCHAR(100) NULL,
  area          VARCHAR(100) NULL,
  x             DOUBLE NULL,
  y             DOUBLE NULL,
  z             DOUBLE NULL,
  disposition   VARCHAR(32) NULL,         -- how it ended; set when closed
  backup_requested_at     DATETIME NULL,  -- an officer asked for backup (cleared when another unit joins)
  backup_urgent           TINYINT(1) NOT NULL DEFAULT 0, -- officer needs assistance
  backup_requested_by     VARCHAR(100) NULL,
  backup_requested_unit   INT NULL,       -- the asking unit; another unit answers it
  supervisor_requested_at DATETIME NULL,  -- cleared when a unit with a supervisor joins
  supervisor_requested_by VARCHAR(100) NULL,
  created_at    DATETIME NOT NULL,        -- UTC
  updated_at    DATETIME NOT NULL,        -- UTC
  closed_at     DATETIME NULL,            -- UTC; closed or cancelled
  version       INT NOT NULL DEFAULT 1,   -- bumped on every change; stops two dispatchers overwriting each other
  UNIQUE KEY uq_calls_id_server (id, server_id),
  UNIQUE KEY uq_calls_game_event (game_event_id),
  KEY idx_calls_server_status (server_id, status, id),
  CONSTRAINT fk_calls_server FOREIGN KEY (server_id) REFERENCES servers(id),
  -- The event must belong to the same server as the call.
  CONSTRAINT fk_calls_game_event FOREIGN KEY (game_event_id, server_id) REFERENCES game_events(id, server_id)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS units (
  id              INT AUTO_INCREMENT PRIMARY KEY,
  server_id       INT NOT NULL,
  callsign        VARCHAR(32) NOT NULL,   -- e.g. 1-ADAM-12, unique per server
  status          VARCHAR(16) NOT NULL,   -- available, busy, off_duty, dispatched, en_route, on_scene
  current_call_id BIGINT NULL,            -- the call it is on; set exactly when status is dispatched/en_route/on_scene
  created_at      DATETIME NOT NULL,
  updated_at      DATETIME NOT NULL,
  UNIQUE KEY uq_units_server_callsign (server_id, callsign),
  UNIQUE KEY uq_units_id_server (id, server_id),
  KEY idx_units_call (current_call_id, server_id),
  CONSTRAINT fk_units_server FOREIGN KEY (server_id) REFERENCES servers(id),
  -- A unit can only be on a call of its own server.
  CONSTRAINT fk_units_call FOREIGN KEY (current_call_id, server_id) REFERENCES calls(id, server_id)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS call_log (
  id        BIGINT AUTO_INCREMENT PRIMARY KEY,
  server_id INT NOT NULL,
  call_id   BIGINT NOT NULL,
  at        DATETIME NOT NULL,            -- UTC
  actor     VARCHAR(100) NOT NULL,        -- who did it: a username, "api key" or "game server"
  action    VARCHAR(32) NOT NULL,         -- created, status, priority, unit_assigned, unit_unassigned, note
  detail    VARCHAR(500) NOT NULL,
  KEY idx_call_log_call (call_id, server_id, id),
  CONSTRAINT fk_call_log_call FOREIGN KEY (call_id, server_id) REFERENCES calls(id, server_id)
) ENGINE=InnoDB;

-- Crews: the officers in each unit (see crew.go). An officer is on at most
-- one unit per server; the unit must belong to that server.
CREATE TABLE IF NOT EXISTS unit_crew (
  server_id INT NOT NULL,
  user_id   INT NOT NULL,
  unit_id   INT NOT NULL,
  joined_at DATETIME NOT NULL,             -- UTC
  PRIMARY KEY (server_id, user_id),
  KEY idx_unit_crew_unit (unit_id, server_id),
  CONSTRAINT fk_unit_crew_unit FOREIGN KEY (unit_id, server_id) REFERENCES units(id, server_id),
  CONSTRAINT fk_unit_crew_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB;
