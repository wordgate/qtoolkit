// Package geoip looks up the country of an IP address in MaxMind's GeoLite2-Country database.
//
// It needs no configuration. The database is downloaded from a mirror into the user cache directory and downloaded
// again when the file is more than a day old.
//
//	country, err := geoip.Country("8.8.8.8") // "US"
package geoip

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/oschwald/geoip2-golang"
	"github.com/spf13/viper"
)

const (
	defaultDownloadURL = "https://raw.githubusercontent.com/Loyalsoldier/geoip/release/GeoLite2-Country.mmdb"
	dbFileName         = "GeoLite2-Country.mmdb"
	maxAge             = 24 * time.Hour
	retryAfter         = time.Minute
	downloadTimeout    = 5 * time.Minute
)

var (
	// ErrNotInitialized means there is no database yet. A download is running or will be tried again.
	ErrNotInitialized = errors.New("geoip: not initialized")
	ErrInvalidIP      = errors.New("geoip: invalid IP address")
)

type database struct {
	path    string // the cache file
	opened  sync.Once
	pathErr error
	running sync.WaitGroup // the download

	mu      sync.Mutex // guards the fields below, and the reader against being closed during a lookup
	reader  *geoip2.Reader
	saved   time.Time // when the reader's file was downloaded
	busy    bool
	lastTry time.Time
}

var current = &database{}

// Country returns the ISO 3166-1 alpha-2 country code of an IP address, "" for an address the database does not
// know, such as a private one. It never waits for a download.
func Country(ip string) (string, error) {
	d := current
	d.opened.Do(d.openCached)
	if d.pathErr != nil {
		return "", d.pathErr
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return "", fmt.Errorf("%w: %s", ErrInvalidIP, ip)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	// Checked on every lookup, so that a process that runs for weeks refreshes too.
	if (d.reader == nil || time.Since(d.saved) > maxAge) && !d.busy && time.Since(d.lastTry) >= retryAfter {
		d.busy, d.lastTry = true, time.Now()
		from := viper.GetString("geoip.download_url")
		if from == "" {
			from = defaultDownloadURL
		}
		d.running.Go(func() { d.refresh(from) })
	}
	if d.reader == nil {
		return "", ErrNotInitialized
	}
	record, err := d.reader.Country(parsed)
	if err != nil {
		return "", fmt.Errorf("geoip: lookup failed: %w", err)
	}
	return record.Country.IsoCode, nil
}

// openCached loads the file an earlier run left, however old it is.
func (d *database) openCached() {
	if d.path == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			d.pathErr = fmt.Errorf("geoip: cannot determine cache directory: %w", err)
			return
		}
		d.path = filepath.Join(dir, "qtoolkit", "geoip", dbFileName)
	}
	info, err := os.Stat(d.path)
	if err != nil {
		return
	}
	reader, err := geoip2.Open(d.path)
	if err != nil {
		log.Printf("geoip: cached database is broken: %v", err)
		return
	}
	d.reader, d.saved = reader, info.ModTime()
}

func (d *database) refresh(from string) {
	if err := d.download(from); err != nil {
		// A download URL can carry a licence key; url.Error would print it.
		var withURL *url.Error
		if errors.As(err, &withURL) {
			err = withURL.Err
		}
		log.Printf("geoip: database download failed: %v", err)
	}
	d.mu.Lock()
	d.busy = false
	d.mu.Unlock()
}

// download replaces the cache file and the reader, but only with a file that arrived whole and opens.
func (d *database) download(from string) error {
	client := &http.Client{Timeout: downloadTimeout}
	resp, err := client.Get(from)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	dir := filepath.Dir(d.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// A name of its own: other processes on the machine share the cache directory.
	tmp, err := os.CreateTemp(dir, dbFileName+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // finds nothing after the rename
	_, err = io.Copy(tmp, resp.Body)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	reader, err := geoip2.Open(tmp.Name())
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), d.path); err != nil {
		reader.Close()
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reader != nil {
		d.reader.Close()
	}
	d.reader, d.saved = reader, time.Now()
	return nil
}
