-- 006_game_events.sql  (MySQL 8)
-- Game servers can now send events (911 calls, reported crimes, heartbeats)
-- to POST /api/ingest/events.
--
--   servers.ingest_key_version  new: which ingest key the server currently
--                               has. The key itself is never stored: the API
--                               derives it from INGEST_MASTER_KEY and this
--                               number. Bumping it (go run ./cmd/ingestkey
--                               -rotate) cancels the old key.
--   game_events                 new: every accepted event, once. The pair
--                               (server_id, event_id) is unique, so a game
--                               server can safely resend an event it isn't
--                               sure arrived.
--
-- BEFORE RUNNING: take a dump. Run as root (the app user can't create
-- tables), then start the NEW backend.
--
-- Safe to run again: every step checks whether its change is already there.

DROP PROCEDURE IF EXISTS migrate_006_game_events;

DELIMITER //
CREATE PROCEDURE migrate_006_game_events()
BEGIN
  DECLARE n INT DEFAULT 0;

  SELECT COUNT(*) INTO n FROM information_schema.columns
   WHERE table_schema = DATABASE() AND table_name = 'servers' AND column_name = 'ingest_key_version';
  IF n = 0 THEN
    ALTER TABLE servers ADD COLUMN ingest_key_version INT NOT NULL DEFAULT 1 AFTER api_key_created_at;
  END IF;
END//
DELIMITER ;

CALL migrate_006_game_events();

DROP PROCEDURE IF EXISTS migrate_006_game_events;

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
  KEY idx_game_events_server_id (server_id, id),
  KEY idx_game_events_server_type (server_id, type, id),
  CONSTRAINT fk_game_events_server FOREIGN KEY (server_id) REFERENCES servers(id)
) ENGINE=InnoDB;

SELECT 'game_events ready' AS result,
       (SELECT COUNT(*) FROM servers) AS servers,
       (SELECT MIN(ingest_key_version) FROM servers) AS min_key_version;
