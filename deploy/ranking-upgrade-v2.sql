-- Existing v1 installation only. Keep serving disabled until -check-rankings passes.
-- A changed price epoch makes the v2 worker discard and rebuild v1 facts and hours.
UPDATE group_ranking_meta SET serving=0,ready=0,version=2,price_epoch=price_epoch+1 WHERE id=1 AND version=1;
