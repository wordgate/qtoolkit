# geoip

Country of an IP address, from MaxMind's GeoLite2-Country database.

```go
country, err := geoip.Country("8.8.8.8") // "US"; "" for an address the database does not know
```

`Country` never waits for a download:

- Without a database it starts one in the background and returns `geoip.ErrNotInitialized`. Later calls try again,
  at most once a minute.
- A database file more than 24 hours old still answers while a lookup has it downloaded again, after a restart and
  in a process that keeps running.
- A download replaces the file only if it arrived whole and opens as a database.

The file is `qtoolkit/geoip/GeoLite2-Country.mmdb` in the user cache directory (`~/.cache` on Linux,
`~/Library/Caches` on macOS), so a service needs `HOME` or `XDG_CACHE_HOME`. Download failures go to the standard
logger, without the URL.

The only setting, `geoip.download_url`, is in [geoip_config.yml](geoip_config.yml).
