-- Meters start collecting at 07:00 instead of 08:00 (Ben, 29 Oct 2026): the
-- morning wind is worth seeing before the 08:00 start. Spots given another
-- start hour by hand keep it.
ALTER TABLE `spots` ALTER COLUMN `collect_start_hour` SET DEFAULT 7;
UPDATE `spots` SET `collect_start_hour` = 7 WHERE `collect_start_hour` = 8;
