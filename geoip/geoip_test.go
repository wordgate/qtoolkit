package geoip

import (
	"bytes"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// mmdb builds the smallest GeoLite2-Country file there is: every address
// below 128.0.0.0 is in country, every other one is unknown.
func mmdb(country string) []byte {
	str := func(s string) []byte { return append([]byte{0x40 | byte(len(s))}, s...) }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	u16 := func(v byte) []byte { return []byte{0xA1, v} }

	// One node with 24-bit records: left points at offset 0 of the data, which
	// is node count + 16; right holds the node count, which means "not found".
	tree := []byte{0, 0, 17, 0, 0, 1}
	data := join([]byte{0xE1}, str("country"), []byte{0xE1}, str("iso_code"), str(country))
	meta := join([]byte{0xE9},
		str("binary_format_major_version"), u16(2),
		str("binary_format_minor_version"), []byte{0xA0},
		str("build_epoch"), []byte{0x01, 0x02, 1},
		str("database_type"), str("GeoLite2-Country"),
		str("description"), []byte{0xE0},
		str("ip_version"), u16(4),
		str("languages"), []byte{0x00, 0x04},
		str("node_count"), []byte{0xC1, 1},
		str("record_size"), u16(24),
	)
	return join(tree, make([]byte, 16), data, []byte("\xab\xcd\xefMaxMind.com"), meta)
}

// mirror serves what answer writes and counts the requests.
func mirror(t *testing.T, answer http.HandlerFunc) (string, *atomic.Int32) {
	t.Helper()
	hits := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL, hits
}

func serve(country string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.Write(mmdb(country)) }
}

// held answers only after release is called. Defer it: the server's Close waits for the handler.
func held(answer http.HandlerFunc) (http.HandlerFunc, func()) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	return func(w http.ResponseWriter, r *http.Request) {
		<-gate
		answer(w, r)
	}, release
}

// cached writes a database file that was downloaded age ago.
func cached(t *testing.T, content []byte, age time.Duration) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), dbFileName)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-age)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
	return path
}

// use gives the test a database of its own, cached at path and downloaded from url.
func use(t *testing.T, url, path string) {
	viper.Set("geoip.download_url", url)
	current = &database{path: path}
	t.Cleanup(wait)
}

// wait blocks until no download is running.
func wait() { current.running.Wait() }

// since sets how long ago the last download was tried.
func since(ago time.Duration) {
	current.mu.Lock()
	defer current.mu.Unlock()
	current.lastTry = time.Now().Add(-ago)
}

// country calls Country and fails the test if the call waits.
func country(t *testing.T, ip string) (string, error) {
	t.Helper()
	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := Country(ip)
		done <- result{code, err}
	}()
	select {
	case r := <-done:
		return r.code, r.err
	case <-time.After(2 * time.Second):
		t.Fatal("Country waited for the download")
		return "", nil
	}
}

func want(t *testing.T, code string) {
	t.Helper()
	got, err := country(t, "8.8.8.8")
	if err != nil || got != code {
		t.Fatalf("Country = %q, %v; want %q", got, err, code)
	}
}

func wantNone(t *testing.T) {
	t.Helper()
	if got, err := country(t, "8.8.8.8"); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("Country = %q, %v; want ErrNotInitialized", got, err)
	}
}

// onlyFile fails unless path is the one file in its directory and holds content.
func onlyFile(t *testing.T, path string, content []byte) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if content == nil {
		if len(entries) != 0 {
			t.Fatalf("files left behind: %v", entries)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, content) || len(entries) != 1 {
		t.Fatalf("database file changed or files left behind: %v, %v", entries, err)
	}
}

func TestCountry_CachedFile(t *testing.T) {
	url, hits := mirror(t, serve("AU"))
	use(t, url, cached(t, mmdb("US"), 0))

	want(t, "US")
	if got, err := country(t, "192.168.1.1"); err != nil || got != "" {
		t.Fatalf("unknown address = %q, %v", got, err)
	}
	if _, err := country(t, "not-an-ip"); !errors.Is(err, ErrInvalidIP) {
		t.Fatalf("err = %v, want ErrInvalidIP", err)
	}
	wait()
	if hits.Load() != 0 {
		t.Fatalf("%d downloads of a fresh database", hits.Load())
	}
}

func TestCountry_NoDatabaseStartsOneDownload(t *testing.T) {
	answer, release := held(serve("US"))
	defer release()
	url, hits := mirror(t, answer)
	use(t, url, filepath.Join(t.TempDir(), "new", dbFileName))

	var callers sync.WaitGroup
	errs := make(chan error, 50)
	for range 50 {
		callers.Go(func() {
			_, err := Country("8.8.8.8")
			errs <- err
		})
	}
	done := make(chan struct{})
	go func() { callers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		release()
		<-done
		t.Fatal("Country waited for the download")
	}
	for range 50 {
		if err := <-errs; !errors.Is(err, ErrNotInitialized) {
			t.Fatalf("err = %v, want ErrNotInitialized", err)
		}
	}

	release()
	wait()
	want(t, "US")
	if hits.Load() != 1 {
		t.Fatalf("downloads = %d, want 1", hits.Load())
	}
}

func TestCountry_FailedDownloadRetriesOnceAMinute(t *testing.T) {
	var up atomic.Bool
	url, hits := mirror(t, func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		serve("US")(w, r)
	})
	use(t, url, filepath.Join(t.TempDir(), dbFileName))

	wantNone(t)
	wait()
	up.Store(true)
	for range 10 {
		wantNone(t)
	}
	since(59 * time.Second)
	wantNone(t)
	wait()
	if hits.Load() != 1 {
		t.Fatalf("downloads within a minute = %d, want 1", hits.Load())
	}

	since(61 * time.Second)
	wantNone(t)
	wait()
	want(t, "US")
	if hits.Load() != 2 {
		t.Fatalf("downloads = %d, want 2", hits.Load())
	}
}

var badDownloads = map[string]http.HandlerFunc{
	"not a database": func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("<html>rate limited</html>"))
	},
	"half a database": func(w http.ResponseWriter, _ *http.Request) {
		db := mmdb("AU")
		w.Write(db[:len(db)/2])
	},
	// The bytes are a whole database, so only the transfer says it is cut off.
	"cut off transfer": func(w http.ResponseWriter, _ *http.Request) {
		db := mmdb("AU")
		w.Header().Set("Content-Length", strconv.Itoa(len(db)+100))
		w.Write(db)
	},
}

func TestCountry_BadDownloadIsNotKept(t *testing.T) {
	for name, bad := range badDownloads {
		t.Run(name, func(t *testing.T) {
			url, hits := mirror(t, bad)
			path := filepath.Join(t.TempDir(), dbFileName)
			use(t, url, path)

			wantNone(t)
			wait()
			wantNone(t)
			onlyFile(t, path, nil)
			if hits.Load() != 1 {
				t.Fatalf("downloads = %d, want 1", hits.Load())
			}
		})
		t.Run(name+" over a good one", func(t *testing.T) {
			url, hits := mirror(t, bad)
			path := cached(t, mmdb("US"), 48*time.Hour)
			use(t, url, path)

			want(t, "US")
			wait()
			want(t, "US")
			wait()
			onlyFile(t, path, mmdb("US"))
			if hits.Load() != 1 {
				t.Fatalf("refreshes within a minute = %d, want 1", hits.Load())
			}
		})
	}
}

func TestCountry_BrokenCachedFileIsReplaced(t *testing.T) {
	url, _ := mirror(t, serve("US"))
	path := cached(t, []byte("garbage"), 0)
	use(t, url, path)

	country(t, "8.8.8.8")
	wait()
	want(t, "US")
	onlyFile(t, path, mmdb("US"))
}

func TestCountry_OldFileAnswersWhileRefreshed(t *testing.T) {
	answer, release := held(serve("AU"))
	defer release()
	url, hits := mirror(t, answer)
	path := cached(t, mmdb("US"), 48*time.Hour)
	use(t, url, path)

	want(t, "US")
	want(t, "US")
	release()
	wait()
	want(t, "AU")
	onlyFile(t, path, mmdb("AU"))
	if hits.Load() != 1 {
		t.Fatalf("downloads = %d, want 1", hits.Load())
	}
}

// A process that runs for weeks must refresh too, not only one that restarts.
func TestCountry_FileThatAgesWhileRunningIsRefreshed(t *testing.T) {
	url, hits := mirror(t, serve("AU"))
	use(t, url, cached(t, mmdb("US"), 0))

	want(t, "US")
	wait()
	if hits.Load() != 0 {
		t.Fatalf("%d downloads before the file is a day old", hits.Load())
	}
	current.mu.Lock()
	current.saved = time.Now().Add(-25 * time.Hour) // as if a day had passed
	current.mu.Unlock()
	country(t, "8.8.8.8")
	wait()
	want(t, "AU")
}

func TestCountry_SwapUnderLookups(t *testing.T) {
	url, _ := mirror(t, serve("AU"))
	use(t, url, cached(t, mmdb("US"), 0))
	want(t, "US")

	stop := make(chan struct{})
	var lookups sync.WaitGroup
	for range 8 {
		lookups.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if code, err := Country("8.8.8.8"); err != nil || (code != "US" && code != "AU") {
					t.Errorf("Country = %q, %v", code, err)
					return
				}
			}
		})
	}
	for range 50 {
		if err := current.download(url); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	lookups.Wait()
	want(t, "AU")
}

// A download URL can carry a licence key.
func TestCountry_DownloadURLIsNotLogged(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	use(t, "http://127.0.0.1:1/db?license_key=SECRET", filepath.Join(t.TempDir(), dbFileName))

	_, err := country(t, "8.8.8.8")
	wait()
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out.String(), "connection refused") || strings.Contains(out.String(), "SECRET") {
		t.Fatalf("log = %q", out.String())
	}
}

// Without a cache directory nothing may be written to the working directory.
func TestCountry_NoCacheDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	url, hits := mirror(t, serve("US"))
	use(t, url, "")

	_, err := country(t, "8.8.8.8")
	wait()
	if err == nil || !strings.Contains(err.Error(), "cache directory") || hits.Load() != 0 {
		t.Fatalf("err = %v, downloads = %d", err, hits.Load())
	}
}
