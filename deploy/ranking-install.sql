-- Run once in the selected, initialized RelayGauge schema as its migration administrator.
-- Stop on any error. Only the last statement enables the worker.
CREATE TABLE group_ranking_meta (
 id TINYINT PRIMARY KEY, version INT NOT NULL, enabled BOOLEAN NOT NULL,
 serving BOOLEAN NOT NULL DEFAULT FALSE, ready BOOLEAN NOT NULL, last_id VARBINARY(80) NULL,
 price_epoch BIGINT NOT NULL, built_epoch BIGINT NOT NULL
) ENGINE=InnoDB;
INSERT INTO group_ranking_meta VALUES (1,2,0,0,0,NULL,0,0);
CREATE TABLE group_ranking_dirty (
 seq BIGINT AUTO_INCREMENT PRIMARY KEY, request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL
) ENGINE=InnoDB;
CREATE TABLE group_ranking_facts (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 started_at DATETIME(6) NOT NULL, data MEDIUMBLOB NOT NULL, KEY by_start(started_at)
) ENGINE=InnoDB;
-- Each UTC hour holds all group/model aggregates for that hour.
CREATE TABLE group_ranking_hourly (
 bucket DATETIME PRIMARY KEY, data MEDIUMBLOB NOT NULL
) ENGINE=InnoDB;
ALTER TABLE codex_relay_requests ADD COLUMN ranking_changed DATETIME NULL DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
ALTER TABLE codex_relay_requests MODIFY COLUMN ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
CREATE TRIGGER ranking_codex_relay_requests_delete AFTER DELETE ON codex_relay_requests FOR EACH ROW
 INSERT INTO group_ranking_dirty(request_id) VALUES (OLD.id);
ALTER TABLE codex_relay_request_stations ADD COLUMN ranking_changed DATETIME NULL DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
ALTER TABLE codex_relay_request_stations MODIFY COLUMN ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
CREATE TRIGGER ranking_codex_relay_request_stations_delete AFTER DELETE ON codex_relay_request_stations FOR EACH ROW
 INSERT INTO group_ranking_dirty(request_id) VALUES (OLD.request_id);
ALTER TABLE codex_relay_request_details ADD COLUMN ranking_changed DATETIME NULL DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
ALTER TABLE codex_relay_request_details MODIFY COLUMN ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
CREATE TRIGGER ranking_codex_relay_request_details_delete AFTER DELETE ON codex_relay_request_details FOR EACH ROW
 INSERT INTO group_ranking_dirty(request_id) VALUES (OLD.request_id);
ALTER TABLE codex_relay_request_usage ADD COLUMN ranking_changed DATETIME NULL DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
ALTER TABLE codex_relay_request_usage MODIFY COLUMN ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
CREATE TRIGGER ranking_codex_relay_request_usage_delete AFTER DELETE ON codex_relay_request_usage FOR EACH ROW
 INSERT INTO group_ranking_dirty(request_id) VALUES (OLD.request_id);
ALTER TABLE codex_relay_request_costs ADD COLUMN ranking_changed DATETIME NULL DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
ALTER TABLE codex_relay_request_costs MODIFY COLUMN ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
CREATE TRIGGER ranking_codex_relay_request_costs_delete AFTER DELETE ON codex_relay_request_costs FOR EACH ROW
 INSERT INTO group_ranking_dirty(request_id) VALUES (OLD.request_id);
ALTER TABLE codex_cache_estimates ADD COLUMN ranking_changed DATETIME NULL DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
ALTER TABLE codex_cache_estimates MODIFY COLUMN ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
CREATE TRIGGER ranking_codex_cache_estimates_delete AFTER DELETE ON codex_cache_estimates FOR EACH ROW
 INSERT INTO group_ranking_dirty(request_id) VALUES (OLD.request_id);
ALTER TABLE codex_relay_billing ADD COLUMN ranking_changed DATETIME NULL DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
ALTER TABLE codex_relay_billing MODIFY COLUMN ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE, ALGORITHM=INSTANT;
CREATE TRIGGER ranking_codex_relay_billing_delete AFTER DELETE ON codex_relay_billing FOR EACH ROW
 INSERT INTO group_ranking_dirty(request_id) VALUES (OLD.request_id);
CREATE TRIGGER ranking_official_model_prices_insert AFTER INSERT ON official_model_prices FOR EACH ROW
 UPDATE group_ranking_meta SET price_epoch=price_epoch+1 WHERE id=1;
CREATE TRIGGER ranking_official_model_prices_update AFTER UPDATE ON official_model_prices FOR EACH ROW
 UPDATE group_ranking_meta SET price_epoch=price_epoch+1 WHERE id=1 AND (BINARY OLD.model <> BINARY NEW.model OR NOT (JSON_EXTRACT(OLD.data,'$.version','$.active') <=> JSON_EXTRACT(NEW.data,'$.version','$.active')));
CREATE TRIGGER ranking_official_model_prices_delete AFTER DELETE ON official_model_prices FOR EACH ROW
 UPDATE group_ranking_meta SET price_epoch=price_epoch+1 WHERE id=1;
CREATE TRIGGER ranking_official_model_price_history_insert AFTER INSERT ON official_model_price_history FOR EACH ROW
 UPDATE group_ranking_meta SET price_epoch=price_epoch+1 WHERE id=1;
CREATE TRIGGER ranking_official_model_price_history_update AFTER UPDATE ON official_model_price_history FOR EACH ROW
 UPDATE group_ranking_meta SET price_epoch=price_epoch+1 WHERE id=1 AND (OLD.id <> NEW.id OR BINARY OLD.model <> BINARY NEW.model OR NOT (BINARY OLD.data <=> BINARY NEW.data));
CREATE TRIGGER ranking_official_model_price_history_delete AFTER DELETE ON official_model_price_history FOR EACH ROW
 UPDATE group_ranking_meta SET price_epoch=price_epoch+1 WHERE id=1;
UPDATE group_ranking_meta SET enabled=1 WHERE id=1;
