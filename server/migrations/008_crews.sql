-- 008_crews.sql  (MySQL 8)
-- Officers in units, and backup / supervisor requests on calls.
--   unit_crew   new: which officer (a Discord-signed-in member) is in which unit
--   calls       new columns: backup_requested_at, backup_urgent,
--               backup_requested_by, backup_requested_unit,
--               supervisor_requested_at, supervisor_requested_by
--   units       new key (id, server_id) so a crew can point at a unit of
--               its own server only
-- Nothing existing changes meaning; no data is touched.
--
-- Needs 007_dispatch.sql first.
--
-- BEFORE RUNNING: take a dump. Run as root (the app user can't change
-- tables), then start the NEW backend.
--
-- Safe to run again: every step checks whether its change is already there.

DROP PROCEDURE IF EXISTS migrate_008_crews;

DELIMITER //
CREATE PROCEDURE migrate_008_crews()
BEGIN
  DECLARE n INT DEFAULT 0;

  SELECT COUNT(*) INTO n FROM information_schema.statistics
   WHERE table_schema = DATABASE() AND table_name = 'units' AND index_name = 'uq_units_id_server';
  IF n = 0 THEN
    ALTER TABLE units ADD UNIQUE KEY uq_units_id_server (id, server_id);
  END IF;

  SELECT COUNT(*) INTO n FROM information_schema.columns
   WHERE table_schema = DATABASE() AND table_name = 'calls' AND column_name = 'backup_requested_at';
  IF n = 0 THEN
    ALTER TABLE calls
      ADD COLUMN backup_requested_at     DATETIME NULL AFTER disposition,
      ADD COLUMN backup_urgent           TINYINT(1) NOT NULL DEFAULT 0 AFTER backup_requested_at,
      ADD COLUMN backup_requested_by     VARCHAR(100) NULL AFTER backup_urgent,
      ADD COLUMN backup_requested_unit   INT NULL AFTER backup_requested_by,
      ADD COLUMN supervisor_requested_at DATETIME NULL AFTER backup_requested_unit,
      ADD COLUMN supervisor_requested_by VARCHAR(100) NULL AFTER supervisor_requested_at;
  END IF;
END//
DELIMITER ;

CALL migrate_008_crews();

DROP PROCEDURE IF EXISTS migrate_008_crews;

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

SELECT 'crews ready' AS result,
       (SELECT COUNT(*) FROM units) AS units,
       (SELECT COUNT(*) FROM unit_crew) AS crew;
