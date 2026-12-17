// Command proxy gives the conformance suite and the example the https addresses
// that they need, with a certificate made at start:
//
//	proxy <host> 8443=http://127.0.0.1:8080 9443=http://127.0.0.1:8081
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"log"
	"math/big"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	host := os.Args[1]
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1),
		Subject:   pkix.Name{CommonName: host}, // Java refuses an empty one
		DNSNames:  []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		log.Fatal(err)
	}
	config := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	failed := make(chan error)
	for _, arg := range os.Args[2:] {
		port, target, _ := strings.Cut(arg, "=")
		to, err := url.Parse(target)
		if err != nil {
			log.Fatal(err)
		}
		server := &http.Server{Addr: "127.0.0.1:" + port, TLSConfig: config, Handler: &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(to)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
			// The suite builds its own addresses from these.
			r.Out.Header.Set("X-Forwarded-Host", host)
			r.Out.Header.Set("X-Forwarded-Port", port)
			r.Out.Header.Set("X-Forwarded-Uri", r.In.URL.RequestURI())
		}}}
		go func() { failed <- server.ListenAndServeTLS("", "") }()
	}
	log.Fatal(<-failed)
}
