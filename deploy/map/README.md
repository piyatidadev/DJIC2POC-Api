# Offline map

Put the map here as `basemap.pmtiles`. The file is git-ignored. c2-server
serves it at `/api/v1/map/basemap.pmtiles` and needs no restart when it is
added or replaced; reload the page in the browser.

Make it once on a machine with internet, then copy it to the server. It is cut
out of the Protomaps daily build of OpenStreetMap (https://maps.protomaps.com/builds
lists the dates) with the `pmtiles` command
(https://github.com/protomaps/go-pmtiles/releases):

```sh
pmtiles extract https://build.protomaps.com/<YYYYMMDD>.pmtiles basemap.pmtiles --bbox=97.3,5.6,105.7,20.5
pmtiles show basemap.pmtiles
```

That box is Thailand, about 0.9 GB (December 2026). For a test area only, use a smaller box
(west,south,east,north). Outside the box the map is empty.

On Linux the container's user must be able to read it: `chmod 644 basemap.pmtiles`.

Use a build of the Protomaps basemap, version 4: the web console's style expects its layers.
The data is © OpenStreetMap contributors (ODbL); the map shows that credit.
