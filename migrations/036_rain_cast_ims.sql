-- rain_cast_ims: the same rain forecast as rain_cast, from the IMS radar
-- frames (squall imsRainStep), shown beside RainViewer on /rain.
CREATE TABLE IF NOT EXISTS `rain_cast_ims` LIKE `rain_cast`;
