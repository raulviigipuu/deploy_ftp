package uploader

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/raulviigipuu/deploy_ftp/internal/config"
)

func TestTemporaryTransferError(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"missing reply", fmt.Errorf("store file: %w", errors.Join(io.EOF)), true},
		{"transient FTP reply", &textproto.Error{Code: 426, Msg: "transfer aborted"}, true},
		{"permanent FTP reply after sending data", errors.Join(io.ErrUnexpectedEOF, &textproto.Error{Code: 552, Msg: "quota exceeded"}), false},
		{"size mismatch", fmt.Errorf("%w: expected 10 bytes", errSizeMismatch), true},
		{"local read failure", errors.New("read local file: permission denied"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := temporaryTransferError(tt.err); got != tt.want {
				t.Errorf("temporaryTransferError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestFTPTraceRedactsCredentialsAcrossWrites(t *testing.T) {
	cfg := &config.Config{FTPUser: "ftp-user", FTPPass: "ftp-user-secret"}
	var output bytes.Buffer
	trace := ftpTrace{output: &output, log: newFTPLog(cfg, true)}

	for _, chunk := range []string{
		"USER ftp-", "user\r\nPASS ftp-user-", "secret\r", "\n",
		"230 Echo ftp-user and ftp-user-se", "cret\r\nSTOR /photo.jpg\r\n",
	} {
		if n, err := io.WriteString(&trace, chunk); n != len(chunk) || err != nil {
			t.Fatalf("trace.Write(%q) = %d, %v", chunk, n, err)
		}
	}

	want := "ftp: USER [redacted]\nftp: PASS [redacted]\nftp: 230 Echo [redacted] and [redacted]\nftp: STOR /photo.jpg\n"
	if got := output.String(); strings.Contains(got, cfg.FTPUser) || got != want {
		t.Errorf("unexpected trace output %q", got)
	}
}

func testSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}

func TestTLSDataConnGracefulCloseTLS13(t *testing.T) {
	cert := testSelfSignedCert(t)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	payload := bytes.Repeat([]byte("knighthopper-open-props-css-data"), 2048) // 64 KB
	clientTLS := &tls.Config{
		ServerName:         "localhost",
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
		ClientSessionCache: tls.NewLRUClientSessionCache(32),
	}

	// Run two sequential uploads on the same ClientSessionCache to verify both
	// clean TLS 1.3 shutdown (no TCP RST from unread NewSessionTicket) and
	// session resumption on the second connection.
	for i := range 2 {
		type serverResult struct {
			data []byte
			err  error
		}
		done := make(chan serverResult, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				done <- serverResult{err: err}
				return
			}
			defer conn.Close()
			// Small delay so the client finishes writing and calls Close()
			// before the server finishes reading — reproducing Pure-FTPd's
			// 451 / TCP RST race when Close() doesn't drain TLS 1.3 records.
			time.Sleep(15 * time.Millisecond)
			got, err := io.ReadAll(conn)
			done <- serverResult{data: got, err: err}
		}()

		raw, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		dc := &tlsDataConn{
			Conn: tls.Client(&ftpSocket{Conn: raw}, clientTLS),
			raw:  raw,
		}
		if _, err := dc.Write(payload); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		if i == 1 && !dc.ConnectionState().DidResume {
			t.Errorf("second connection did not resume TLS session")
		}
		if err := dc.Close(); err != nil {
			t.Fatalf("close %d: %v", i, err)
		}

		res := <-done
		if res.err != nil {
			t.Fatalf("server read %d failed: %v", i, res.err)
		}
		if !bytes.Equal(res.data, payload) {
			t.Fatalf("server read %d got %d bytes, want %d", i, len(res.data), len(payload))
		}
	}
}
