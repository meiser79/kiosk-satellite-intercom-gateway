// Command ks-intercom-gateway rings Kiosk Satellite intercoms when a SIP
// account on an Asterisk PBX is called.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"ks-intercom-gateway/src/gateway"
)

// The HA app's fixed places: the configuration in app_config, the UI on
// the ingress port, the kiosks' callbacks on 2325 and 2326.
const (
	configDir  = "/config"
	uiAddr     = ":8099"
	sigPort    = 2325
	sigTLSPort = 2326
)

func selfSigned() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "ks-intercom-gateway"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

func main() {
	logs := &gateway.LogBuffer{}
	log.SetOutput(io.MultiWriter(os.Stderr, logs))
	log.SetFlags(log.Ltime)

	store, err := gateway.OpenStore(configDir)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	mgr := gateway.NewManager(store, sigPort, sigTLSPort)
	if slug := gateway.AppSlug(); slug != "" {
		mgr.Relay().SetSlug(slug)
		log.Printf("relay: app slug %s", slug)
	} else {
		log.Printf("relay: app slug unknown, Intercom Satellite must be given it by hand")
	}
	disc := gateway.NewDiscovery()
	if err := disc.Start(); err != nil {
		log.Printf("mdns: %v", err)
	} else {
		mgr.SetDiscovery(disc)
		defer disc.Close()
	}
	cert, certErr := selfSigned()
	if certErr == nil {
		mgr.ServeLines(&cert)
	} else {
		mgr.ServeLines(nil)
	}
	if err := mgr.Reload(store.Get()); err != nil {
		log.Printf("start: %v", err)
	}

	// Callback listeners for the kiosks' answers, plain and TLS.
	sig := mgr.SignalHandler()
	go func() {
		log.Printf("signal listener on :%d", sigPort)
		srv := &http.Server{Addr: ":" + strconv.Itoa(sigPort), Handler: sig, ReadHeaderTimeout: 10 * time.Second}
		log.Fatal(srv.ListenAndServe())
	}()
	if certErr == nil {
		go func() {
			srv := &http.Server{Addr: ":" + strconv.Itoa(sigTLSPort), Handler: sig, ReadHeaderTimeout: 10 * time.Second,
				TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
			log.Printf("signal listener (TLS) on :%d", sigTLSPort)
			log.Fatal(srv.ListenAndServeTLS("", ""))
		}()
	}

	srv := &http.Server{Addr: uiAddr, Handler: gateway.IngressOnly(gateway.NewUI(store, mgr, logs)), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("ks-intercom-gateway %s, UI on %s, config in %s", gateway.Version, uiAddr, configDir)
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Printf("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	mgr.Close()
}
