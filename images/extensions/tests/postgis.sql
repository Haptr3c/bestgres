CREATE EXTENSION postgis_topology CASCADE;
SELECT postgis_full_version();
CREATE TABLE places (name text, geom geometry(Point, 4326));
INSERT INTO places VALUES ('Berlin', ST_SetSRID(ST_MakePoint(13.405, 52.52), 4326)), ('Paris', ST_SetSRID(ST_MakePoint(2.3522, 48.8566), 4326));
CREATE INDEX ON places USING gist (geom);
-- What each library is needed for: GEOS, PROJ with its database, json-c, protobuf-c and libxml2
SELECT CASE
  WHEN round((SELECT ST_Distance(a.geom::geography, b.geom::geography) FROM places a, places b WHERE a.name = 'Berlin' AND b.name = 'Paris') / 1000) <> 880 THEN 'wrong distance'
  WHEN round(ST_Area(ST_Buffer(ST_MakePoint(0, 0), 10, 100))) <> 314 THEN 'GEOS does not work'
  WHEN round(ST_X(ST_Transform((SELECT geom FROM places WHERE name = 'Berlin'), 32633))) NOT BETWEEN 391000 AND 393000 THEN 'PROJ does not work'
  WHEN ST_AsText(ST_GeomFromGeoJSON('{"type":"Point","coordinates":[1,2]}')) <> 'POINT(1 2)' THEN 'GeoJSON does not work'
  WHEN ST_AsText(ST_GeomFromGML('<gml:Point xmlns:gml="http://www.opengis.net/gml"><gml:coordinates>1,2</gml:coordinates></gml:Point>')) <> 'POINT(1 2)' THEN 'GML does not work'
  WHEN (SELECT length(ST_AsMVT(t)) FROM (SELECT ST_AsMVTGeom(ST_MakePoint(1, 2), ST_MakeEnvelope(0, 0, 10, 10)) AS geom) t) = 0 THEN 'vector tiles do not work'
  WHEN topology.CreateTopology('topo', 4326) IS NULL THEN 'topology does not work'
  ELSE 'ok' END;
