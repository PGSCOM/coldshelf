package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/CAOShurong/coldshelf/internal/server"
)

// lanOptions are the serve flags of authenticated LAN mode (docs/LAN.md).
type lanOptions struct {
	enabled      bool
	tokenFile    string
	tlsCert      string
	tlsKey       string
	selfSigned   bool
	allowedHosts []string
	allowWrites  bool
}

func (o *lanOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "lan", false, "serve on the network with TLS and a token (docs/LAN.md)")
	flags.StringVar(&o.tokenFile, "token-file", "", "LAN token file (coldshelf token new)")
	flags.StringVar(&o.tlsCert, "tls-cert", "", "TLS certificate (PEM) for --lan")
	flags.StringVar(&o.tlsKey, "tls-key", "", "TLS private key (PEM) for --lan")
	flags.BoolVar(&o.selfSigned, "tls-self-signed", false, "generate an in-memory self-signed certificate for --lan")
	flags.Func("allowed-host", "host name or IP that LAN browsers use (repeatable)", func(value string) error {
		value = strings.TrimSpace(value)
		if value == "" || strings.ContainsAny(value, "/: ") && net.ParseIP(strings.Trim(value, "[]")) == nil {
			return fmt.Errorf("invalid host %q: give a bare name or IP, without scheme or port", value)
		}
		o.allowedHosts = append(o.allowedHosts, value)
		return nil
	})
	flags.BoolVar(&o.allowWrites, "lan-allow-writes", false, "let LAN clients start scans, verifications and other changes")
}

func (o lanOptions) validate(listen string) error {
	if !o.enabled {
		for flagName, set := range map[string]bool{
			"--token-file": o.tokenFile != "", "--tls-cert": o.tlsCert != "", "--tls-key": o.tlsKey != "",
			"--tls-self-signed": o.selfSigned, "--allowed-host": len(o.allowedHosts) > 0, "--lan-allow-writes": o.allowWrites,
		} {
			if set {
				return fmt.Errorf("%s requires --lan", flagName)
			}
		}
		return server.ValidateLoopbackAddress(listen)
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("invalid --listen address: %w", err)
	}
	if o.tokenFile == "" {
		return errors.New("--lan requires --token-file (create one with: coldshelf token new --out FILE)")
	}
	if o.selfSigned == (o.tlsCert != "" || o.tlsKey != "") {
		return errors.New("--lan requires TLS: pass either --tls-cert and --tls-key, or --tls-self-signed")
	}
	if !o.selfSigned && (o.tlsCert == "" || o.tlsKey == "") {
		return errors.New("--tls-cert and --tls-key must be given together")
	}
	if ip := net.ParseIP(host); (host == "" || ip != nil && ip.IsUnspecified()) && len(o.allowedHosts) == 0 {
		return errors.New("--listen on all interfaces needs --allowed-host with the name or IP that LAN browsers use")
	}
	return nil
}

// config loads the token and TLS material. It returns nil when LAN mode is off.
func (o lanOptions) config(listen string) (*server.LANConfig, string, error) {
	if !o.enabled {
		return nil, "", nil
	}
	token, err := server.ReadTokenFile(o.tokenFile)
	if err != nil {
		return nil, "", err
	}
	hosts := append([]string(nil), o.allowedHosts...)
	// A concrete listen IP is what LAN browsers type, so it is always allowed.
	if host, _, _ := net.SplitHostPort(listen); host != "" {
		if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
			hosts = append(hosts, host)
		}
	}
	var tlsConfig *tls.Config
	var fingerprint string
	if o.selfSigned {
		tlsConfig, fingerprint, err = server.SelfSignedTLS(hosts)
	} else {
		tlsConfig, fingerprint, err = server.LoadTLS(o.tlsCert, o.tlsKey)
	}
	if err != nil {
		return nil, "", fmt.Errorf("TLS: %w", err)
	}
	return &server.LANConfig{Token: token, AllowedHosts: hosts, AllowWrites: o.allowWrites, TLS: tlsConfig}, fingerprint, nil
}

func printLANStatus(w io.Writer, cfg server.LANConfig, fingerprint string) {
	access := "read-only (start with --lan-allow-writes to allow changes)"
	if cfg.AllowWrites {
		access = "read and write"
	}
	hosts := "loopback only"
	if len(cfg.AllowedHosts) > 0 {
		hosts = strings.Join(cfg.AllowedHosts, ", ")
	}
	fmt.Fprintf(w, "LAN:     on, TLS, token required for non-loopback clients\nAccess:  %s\nHosts:   %s\nSHA-256: %s\n", access, hosts, fingerprint)
}

func tokenCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "new" {
		return errors.New("usage: coldshelf token new --out FILE")
	}
	flags := flag.NewFlagSet("token new", flag.ContinueOnError)
	flags.SetOutput(stderr)
	out := flags.String("out", "", "token file to create (never overwritten)")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *out == "" || flags.NArg() > 0 {
		return errors.New("usage: coldshelf token new --out FILE")
	}
	if err := server.WriteTokenFile(*out); err != nil {
		return fmt.Errorf("create token file: %w", err)
	}
	fmt.Fprintf(stdout, "Token written to %s (mode 0600). Keep it private; pass it with --token-file.\n", *out)
	return nil
}
