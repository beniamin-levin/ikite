-- Rain forecast for Kiryat Haim / Kiryat Yam (internal/squall/rain.go).
-- rain_cast: what every radar frame forecast, in minutes from the frame, raw
-- (before the tuned correction `scale`, which the alert and page apply).
CREATE TABLE IF NOT EXISTS `rain_cast` (
  `frame_at`    DATETIME   NOT NULL,
  `fetched_at`  DATETIME   NOT NULL,
  `start_min`   FLOAT      NULL,
  `end_min`     FLOAT      NULL,
  `end_open`    TINYINT(1) NOT NULL DEFAULT 0,
  `peak_dbz`    TINYINT    NULL,
  `peak_mmh`    FLOAT      NULL,
  `mean_mmh`    FLOAT      NULL,
  `total_mm`    FLOAT      NULL,
  `speed_kmh`   FLOAT      NULL,
  `heading_deg` SMALLINT   NULL,
  `dist_km`     FLOAT      NULL,
  `bearing_deg` SMALLINT   NULL,
  `scale`       FLOAT      NOT NULL DEFAULT 1,
  -- disk-mean rain rate (mm/h) every 2 minutes from the frame, raw times
  `curve`       VARCHAR(1500) NULL,
  PRIMARY KEY (`frame_at`)
);

-- rain_report: when it actually started or stopped raining, from Ben's
-- replies to the rain bot (source telegram) or entered by hand (manual).
CREATE TABLE IF NOT EXISTS `rain_report` (
  `id`          INT          NOT NULL AUTO_INCREMENT,
  `kind`        VARCHAR(8)   NOT NULL,
  `at`          DATETIME     NOT NULL,
  `received_at` DATETIME     NOT NULL,
  `source`      VARCHAR(16)  NOT NULL,
  `text`        VARCHAR(255) NOT NULL,
  PRIMARY KEY (`id`),
  KEY `idx_rain_report_at` (`at`)
);

-- rain_model: hourly model precipitation at the spot (Open-Meteo best match),
-- the rain of the hour ending at `period` (Open-Meteo sums the hour before).
CREATE TABLE IF NOT EXISTS `rain_model` (
  `period`     DATETIME NOT NULL,
  `mm`         FLOAT    NOT NULL,
  `prob`       TINYINT  NULL,
  `fetched_at` DATETIME NOT NULL,
  PRIMARY KEY (`period`)
);
