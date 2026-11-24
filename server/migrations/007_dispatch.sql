-- 007_dispatch.sql  (MySQL 8)
-- Dispatch (CAD): new tables calls, units and call_log, and a key on
-- game_events so a call can point at the event that created it.
-- Nothing existing changes; no data is touched.
--
-- Needs 006_game_events.sql first.
--
-- BEFORE RUNNING: take a dump. Run as root (the app user can't create
-- tables), then start the NEW backend.
--
-- Safe to run again: every step checks whether its change is already there.

DROP PROCEDURE IF EXISTS migrate_007_dispatch;

DELIMITER //
CREATE PROCEDURE migrate_007_dispatch()
BEGIN
  DECLARE n INT DEFAULT 0;

  SELECT COUNT(*) INTO n FROM information_schema.statistics
   WHERE table_schema = DATABASE() AND table_name = 'game_events' AND index_name = 'uq_game_events_id_server';
  IF n = 0 THEN
    ALTER TABLE game_events ADD UNIQUE KEY uq_game_events_id_server (id, server_id);
  END IF;
END//
DELIMITER ;

CALL migrate_007_dispatch();

DROP PROCEDURE IF EXISTS migrate_007_dispatch;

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

SELECT 'dispatch tables ready' AS result,
       (SELECT COUNT(*) FROM calls) AS calls,
       (SELECT COUNT(*) FROM units) AS units;
