-- Optional isolated experiment only. Set @rg_marker_action to 'install' or
-- 'rollback' in a fresh migration session. Stop and disconnect on any error.
-- Serialize this script, not arbitrary DDL. All other writers and schema
-- changes must be stopped separately. Disconnect also releases the lock.
SET @rg_lock = SHA2(CONCAT('rg_marker_v2:',DATABASE()),256);
SET @rg_locked = GET_LOCK(@rg_lock,0);
CREATE TEMPORARY TABLE rg_marker_plan (
 n TINYINT PRIMARY KEY,
 src VARCHAR(64) CHARACTER SET ascii NOT NULL,
 locked BOOLEAN CONSTRAINT rg_marker_migration_busy CHECK (locked=1),
 valid_action BOOLEAN CONSTRAINT rg_marker_unknown_action CHECK (valid_action=1),
 valid_meta BOOLEAN CONSTRAINT rg_marker_requires_v2 CHECK (valid_meta=1),
 valid_tables BOOLEAN CONSTRAINT rg_marker_requires_innodb_tables CHECK (valid_tables=1),
 valid_triggers BOOLEAN CONSTRAINT rg_marker_requires_v2_triggers CHECK (valid_triggers=1),
 valid_pk BOOLEAN CONSTRAINT rg_marker_invalid_primary_key CHECK (valid_pk=1),
 valid_marker BOOLEAN CONSTRAINT rg_marker_invalid_column CHECK (valid_marker=1),
 owned INT CONSTRAINT rg_marker_index_conflict CHECK (owned IN (0,1)),
 ddl TEXT
) ENGINE=InnoDB;
INSERT INTO rg_marker_plan (n,src) VALUES
 (1,'codex_relay_requests'),
 (2,'codex_relay_request_stations'),
 (3,'codex_relay_request_details'),
 (4,'codex_relay_request_usage'),
 (5,'codex_relay_request_costs'),
 (6,'codex_cache_estimates');

-- An absent key scores zero. Only one exact, migration-owned key part
-- scores one. A different part or a composite key fails the whole plan.
UPDATE rg_marker_plan p SET
 locked=(@rg_locked=1) IS TRUE,
 valid_action=(CAST(@rg_marker_action AS BINARY) IN ('install','rollback')) IS TRUE,
 valid_meta=(SELECT COUNT(*)=1 AND COUNT(IF(id=1 AND version=2
    AND (enabled=1 OR @rg_marker_action='rollback'),1,NULL))=1 FROM group_ranking_meta),
 -- Require intact v2 sources and ownership in both directions. An outage
 -- of the worker's dependencies should not prevent dropping our indexes.
 valid_tables=EXISTS(SELECT 1 FROM information_schema.tables t
    WHERE t.table_schema=DATABASE() AND t.engine='InnoDB' AND t.table_name=p.src)
    AND (@rg_marker_action='rollback' OR (SELECT COUNT(*)=4 FROM information_schema.tables t
      WHERE t.table_schema=DATABASE() AND t.engine='InnoDB'
      AND t.table_name IN ('group_ranking_meta','group_ranking_dirty','group_ranking_facts','group_ranking_hourly'))),
 valid_triggers=@rg_marker_action='rollback' OR (SELECT COUNT(*)=7 FROM information_schema.triggers tr
    WHERE tr.trigger_schema=DATABASE() AND tr.action_timing='AFTER'
    AND tr.trigger_name=CONCAT('ranking_',tr.event_object_table,'_',LOWER(tr.event_manipulation))
    AND ((tr.event_object_table=p.src AND tr.event_manipulation='DELETE')
      OR tr.event_object_table IN ('official_model_prices','official_model_price_history'))),
 valid_pk=(SELECT COUNT(*)=1 AND MAX(s.column_name)=IF(p.n=1,'id','request_id')
    FROM information_schema.statistics s WHERE s.table_schema=DATABASE()
    AND s.table_name=p.src AND s.index_name='PRIMARY'),
 valid_marker=EXISTS(SELECT 1 FROM information_schema.columns c
    WHERE c.table_schema=DATABASE() AND c.table_name=p.src AND c.column_name='ranking_changed'
    AND c.column_type='datetime' AND c.is_nullable='YES' AND c.column_default='CURRENT_TIMESTAMP'
    AND c.extra='DEFAULT_GENERATED on update CURRENT_TIMESTAMP INVISIBLE'),
 owned=(
 SELECT COALESCE(SUM(IF(
    CAST(s.index_name AS BINARY)='rg_marker_v2' AND CAST(s.index_comment AS BINARY)='RelayGauge:ranking-marker:v2'
    AND s.seq_in_index=1 AND s.column_name='ranking_changed' AND s.sub_part IS NULL
    AND s.non_unique=1 AND s.index_type='BTREE' AND s.collation='A' AND s.is_visible='YES', 1, 2)),0)
 FROM information_schema.statistics s WHERE s.table_schema=DATABASE()
 AND s.table_name=p.src AND (s.index_name='rg_marker_v2'
    OR (@rg_marker_action='install' AND s.column_name='ranking_changed')));

UPDATE rg_marker_plan SET ddl=CASE
 WHEN @rg_marker_action='install' AND owned=0 THEN CONCAT('ALTER TABLE ',src,
    ' ADD INDEX rg_marker_v2 (ranking_changed) COMMENT ''RelayGauge:ranking-marker:v2'', ALGORITHM=INPLACE, LOCK=NONE')
 WHEN @rg_marker_action='rollback' AND owned=1 THEN CONCAT('ALTER TABLE ',src,
    ' DROP INDEX rg_marker_v2, ALGORITHM=INPLACE, LOCK=NONE')
 WHEN owned IN (0,1) THEN 'DO 0'
END;

-- PREPARE accepts one statement at a time. No permanent routines needed.
SET @rg_ddl = (SELECT ddl FROM rg_marker_plan WHERE n=1);
PREPARE rg_step FROM @rg_ddl;
EXECUTE rg_step;
SET @rg_ddl = (SELECT ddl FROM rg_marker_plan WHERE n=2);
PREPARE rg_step FROM @rg_ddl;
EXECUTE rg_step;
SET @rg_ddl = (SELECT ddl FROM rg_marker_plan WHERE n=3);
PREPARE rg_step FROM @rg_ddl;
EXECUTE rg_step;
SET @rg_ddl = (SELECT ddl FROM rg_marker_plan WHERE n=4);
PREPARE rg_step FROM @rg_ddl;
EXECUTE rg_step;
SET @rg_ddl = (SELECT ddl FROM rg_marker_plan WHERE n=5);
PREPARE rg_step FROM @rg_ddl;
EXECUTE rg_step;
SET @rg_ddl = (SELECT ddl FROM rg_marker_plan WHERE n=6);
PREPARE rg_step FROM @rg_ddl;
EXECUTE rg_step;
DEALLOCATE PREPARE rg_step;
DROP TEMPORARY TABLE rg_marker_plan;
DO RELEASE_LOCK(@rg_lock);
