package tgproxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"time"
)

const discordCDN = "cdn.discordapp.com"

var discordMedia = []string{discordCDN, "media.discordapp.net", "images-ext-1.discordapp.net", "images-ext-2.discordapp.net"}

// Only the TCP destination changes. Discord's client sends its original TLS
// hostname and verifies the certificate itself, including on the sibling CDN.
func (p *WebProxy) dialDiscord(ctx context.Context, host string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	primary := func() (net.Conn, error) {
		attempt, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		return p.direct(attempt, net.JoinHostPort(host, "443"))
	}
	skipPrimary := p.directBlocked(host)
	if !skipPrimary && host != discordCDN {
		if conn, err := primary(); err == nil {
			return conn, nil
		}
	}
	var addresses []string
	if p.Server != nil {
		addresses = p.Server.lookupIPs(ctx, discordCDN)
	} else {
		ips, _ := net.DefaultResolver.LookupNetIP(ctx, "ip4", discordCDN)
		for _, ip := range ips {
			addresses = append(addresses, ip.String())
		}
	}
	var lastErr error = errNoAddress
	for _, address := range addresses {
		ip, err := netip.ParseAddr(address)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attempt, stop := context.WithTimeout(ctx, time.Second)
		conn, err := p.direct(attempt, net.JoinHostPort(ip.String(), "443"))
		stop()
		if err == nil {
			if host != discordCDN && !skipPrimary {
				p.markBlocked(host)
			}
			return conn, nil
		}
		lastErr = err
	}
	if skipPrimary && host != discordCDN {
		conn, err := primary()
		if err == nil {
			p.unblock(host)
			return conn, nil
		}
		lastErr = errors.Join(lastErr, err)
	}
	return nil, lastErr
}

func isDiscordMedia(host string) bool { return slices.Contains(discordMedia, hostKey(host)) }
