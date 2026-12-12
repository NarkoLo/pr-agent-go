// pr-agent-egress runs on the Docker host and forwards exactly two Unix sockets to configured TCP endpoints.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"pr-agent-go/internal/httpapi"
)

func main() {
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "Run pr-agent-egress in its private 0700 directory without arguments")
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := serve(ctx, os.Getenv, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "pr-agent-egress:", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, env func(string) string, stderr io.Writer) error {
	info, err := os.Stat(".")
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return fmt.Errorf("relay needs a private directory with mode 0700")
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()

	const socketDir = "sockets"
	// This child directory is the only directory mounted into the container.
	if err := os.Mkdir(socketDir, 0700); err != nil {
		return err
	}
	// The helper may inherit a restrictive umask from Jenkins.
	if err := os.Chmod(socketDir, 0755); err != nil { // #nosec G302 -- the parent directory stays mode 0700.
		return err
	}
	errs := make(chan error, 2)
	for _, service := range []struct{ name, key, ip string }{
		{"gitea", "GITEA_URL", "PR_AGENT_GITEA_IP"},
		{"llm", "OPENAI_BASE_URL", "PR_AGENT_LLM_IP"},
	} {
		base, err := httpapi.ParseBase(env(service.key))
		if err != nil {
			return fmt.Errorf("%s: %w", service.key, err)
		}
		port := base.Port()
		if port == "" {
			port = "443"
			if base.Scheme == "http" {
				port = "80"
			}
		}
		host := base.Hostname()
		if pinned := env(service.ip); pinned != "" {
			ip, err := netip.ParseAddr(pinned)
			if err != nil {
				return fmt.Errorf("%s must be an IPv4 or IPv6 address", service.ip)
			}
			host = ip.String()
		}
		addr := net.JoinHostPort(host, port)
		socket := filepath.Join(socketDir, service.name+".sock")
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			return err
		}
		// The private parent limits access on the host, while the bind mount permits a nonroot container UID.
		if err := os.Chmod(socket, 0666); err != nil { // #nosec G302 -- socket is only reachable through the private directory or the bind mount.
			_ = listener.Close()
			return err
		}
		workers.Go(func() { errs <- relay(ctx, listener, addr, stderr) })
	}
	ready, err := os.OpenFile("ready", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err := ready.Close(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-errs:
		return err
	}
}

func relay(ctx context.Context, listener *net.UnixListener, addr string, stderr io.Writer) error {
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()

	clients := make(chan struct{}, 16)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	for {
		client, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		select {
		case clients <- struct{}{}:
			workers.Go(func() {
				defer func() { <-clients }()
				defer client.Close()
				dialer := &net.Dialer{Timeout: 15 * time.Second}
				upstream, err := dialer.DialContext(ctx, "tcp", addr)
				if err != nil {
					fmt.Fprintln(stderr, "pr-agent-egress:", err)
					return
				}
				defer upstream.Close()
				stop := context.AfterFunc(ctx, func() {
					_ = upstream.Close()
					_ = client.Close()
				})
				defer stop()
				if tcp, ok := upstream.(*net.TCPConn); ok {
					forward(client, tcp)
				}
			})
		default:
			_ = client.Close()
		}
	}
}

type halfCloseConn interface {
	net.Conn
	CloseWrite() error
}

func forward(left, right halfCloseConn) {
	var copyToLeft sync.WaitGroup
	copyToLeft.Go(func() {
		_, _ = io.Copy(left, right)
		_ = left.CloseWrite()
	})
	_, _ = io.Copy(right, left)
	_ = right.CloseWrite()
	copyToLeft.Wait()
}
