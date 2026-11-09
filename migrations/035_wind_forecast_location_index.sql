-- /forecast and the model-accuracy panel select wind_forecast by location and
-- date. Without this they scanned the whole table (~290k rows, ~0.5 s a page).
ALTER TABLE `wind_forecast`
  ADD INDEX `idx_wind_forecast_location_date` (`location`, `forecast_date`),
  ALGORITHM=INPLACE, LOCK=NONE;
