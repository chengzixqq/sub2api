//go:build unit

package netguard

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

// The resolver is entirely in memory. Each lookup returns the address in
// currentIP. Only the guarded dialer can attempt a real socket connection.
func TestDialRejectsChangedDNSAnswer(t *testing.T) {
	var currentIP atomic.Value
	currentIP.Store([4]byte{192, 0, 2, 1})
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var size uint16
			if err := binary.Read(server, binary.BigEndian, &size); err != nil {
				return
			}
			msg := make([]byte, size)
			if _, err := io.ReadFull(server, msg); err != nil {
				return
			}
			var dns dnsmessage.Message
			if err := dns.Unpack(msg); err != nil || len(dns.Questions) != 1 {
				return
			}
			q := dns.Questions[0]
			dns.Response = true
			dns.RecursionAvailable = true
			if q.Type == dnsmessage.TypeA {
				dns.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class}, Body: &dnsmessage.AResource{A: currentIP.Load().([4]byte)}}}
			}
			answer, err := dns.Pack()
			if err != nil {
				return
			}
			frame := binary.BigEndian.AppendUint16(nil, uint16(len(answer)))
			_, _ = server.Write(append(frame, answer...))
		}()
		return client, nil
	}}
	const host = "upstream.test."
	require.NoError(t, PublicOnly.validateHost(t.Context(), host, resolver))
	currentIP.Store([4]byte{127, 0, 0, 1})
	dialer := NewDialer(net.Dialer{Resolver: resolver}, PublicOnly)
	conn, err := dialer.DialContext(t.Context(), "tcp4", net.JoinHostPort(host, "80"))
	require.Nil(t, conn)
	require.ErrorIs(t, err, ErrBlocked)
}

func TestGuardProxyDoesNotResolveDestinationLocally(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://proxy-target.invalid/resource", nil)
	require.NoError(t, err)
	proxyURL := &url.URL{Scheme: "http", Host: "192.0.2.10:8080"}
	guard := PublicOnly.GuardProxy(func(*http.Request) (*url.URL, error) {
		return proxyURL, nil
	})

	got, err := guard(req)
	require.NoError(t, err)
	require.Equal(t, proxyURL, got)
}

func TestGuardProxyRejectsBlockedLiteralDestination(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://127.0.0.1/resource", nil)
	require.NoError(t, err)
	proxyURL := &url.URL{Scheme: "http", Host: "192.0.2.10:8080"}
	guard := PublicOnly.GuardProxy(func(*http.Request) (*url.URL, error) {
		return proxyURL, nil
	})

	_, err = guard(req)
	require.ErrorIs(t, err, ErrBlocked)
}

func TestNetworkPolicy(t *testing.T) {
	for _, host := range []string{"169.254.169.254", "100.100.100.200", "fd00:ec2::254", "64:ff9b::a9fe:a9fe", "168.63.129.16", "fe80::1%eth0", "::ffff:169.254.169.254", "METADATA.GOOGLE.INTERNAL."} {
		require.True(t, MetadataOnly.BlocksHost(host), host)
		require.True(t, PublicOnly.BlocksHost(host), host)
	}
	for _, host := range []string{"127.0.0.1", "10.11.1.2", "100.64.0.1", "fd00::1", "localhost"} {
		require.False(t, MetadataOnly.BlocksHost(host), host)
		require.True(t, PublicOnly.BlocksHost(host), host)
	}
}

func TestValidateHostCachesSuccessfulDNSValidation(t *testing.T) {
	var lookups atomic.Int32
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		lookups.Add(1)
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var size uint16
			if err := binary.Read(server, binary.BigEndian, &size); err != nil {
				return
			}
			payload := make([]byte, size)
			if _, err := io.ReadFull(server, payload); err != nil {
				return
			}
			var query dnsmessage.Message
			if err := query.Unpack(payload); err != nil || len(query.Questions) != 1 {
				return
			}
			question := query.Questions[0]
			response := query
			response.Response = true
			response.RecursionAvailable = true
			if question.Type == dnsmessage.TypeA {
				response.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: question.Name, Type: question.Type, Class: question.Class},
					Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 123}},
				}}
			}
			packed, err := response.Pack()
			if err != nil {
				return
			}
			framed := binary.BigEndian.AppendUint16(nil, uint16(len(packed)))
			_, _ = server.Write(append(framed, packed...))
		}()
		return client, nil
	}}
	host := fmt.Sprintf("cache-%d.example.", time.Now().UnixNano())
	require.NoError(t, PublicOnly.validateHostCached(t.Context(), host, resolver))
	firstLookupCount := lookups.Load()
	require.Positive(t, firstLookupCount)
	require.NoError(t, PublicOnly.validateHostCached(t.Context(), strings.ToUpper(strings.TrimSuffix(host, ".")), resolver))
	require.Equal(t, firstLookupCount, lookups.Load())
}
