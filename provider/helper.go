package provider

import (
	"fmt"
	"net"
	"os"
	"time"

	sshx "github.com/mokto/terraform-provider-hrobot/internal/ssh"
)

func getenv(k string) string { return os.Getenv(k) }
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func waitTCP(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("timeout waiting for %s", addr)
}

// connectWithRetry retries the SSH handshake until it succeeds or the budget is
// spent. An open port is not a ready sshd: while the host is still booting it
// accepts the TCP connection and resets it mid-handshake
// ("kex_exchange_identification: read: connection reset"), so waitTCP returning
// nil is not enough to start issuing commands.
func connectWithRetry(ip string, auth sshx.Auth, timeout time.Duration) (*sshx.Handle, func(), error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		conn, closeFn, err := sshx.Connect(sshx.Conn{
			Host:                  ip,
			User:                  "root",
			Timeout:               2 * time.Minute,
			Auth:                  auth,
			InsecureIgnoreHostKey: true,
		})
		if err == nil {
			return conn, closeFn, nil
		}
		lastErr = err
		if !time.Now().Add(10 * time.Second).Before(deadline) {
			return nil, nil, fmt.Errorf("ssh handshake to %s did not succeed within %s: %w", ip, timeout, lastErr)
		}
		time.Sleep(10 * time.Second)
	}
}
