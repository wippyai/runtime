// SPDX-License-Identifier: MPL-2.0

package realip

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

const (
	MiddlewareName = "real_ip"

	// Option keys (dot-separated, preferred)
	optionTrustedSubnets = "real_ip.trusted.subnets"
	optionTrustAll       = "real_ip.trust_all"
	optionXFFRightmost   = "real_ip.xff.rightmost"

	// Legacy option keys (deprecated, for backward compatibility)
	legacyTrustedSubnets = "trusted_subnets"

	// Header constants
	trueClientIP  = "True-Client-IP"
	xRealIP       = "X-Real-IP"
	xForwardedFor = "X-Forwarded-For"

	// Default trusted subnets:
	// - 127.0.0.0/8: IPv4 loopback
	// - 10.0.0.0/8: RFC 1918 private (Class A)
	// - 172.16.0.0/12: RFC 1918 private (Class B)
	// - 192.168.0.0/16: RFC 1918 private (Class C)
	// - 169.254.0.0/16: IPv4 link-local
	// - 100.64.0.0/10: CGNAT (RFC 6598, common in cloud environments)
	// - ::1/128: IPv6 loopback
	// - fc00::/7: IPv6 unique local addresses
	// - fe80::/10: IPv6 link-local
	defaultTrustedSubnets = "127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16,100.64.0.0/10,::1/128,fc00::/7,fe80::/10"
)

// getOption retrieves an option value, checking the new dot-separated key first,
// then falling back to the legacy underscore key for backward compatibility
func getOption(options map[string]string, newKey, legacyKey string) string {
	if val, ok := options[newKey]; ok {
		return val
	}
	return options[legacyKey]
}

// parseFlag reads an on/off option the way strconv.ParseBool does, without the spaces
// around it. An empty value is off. ok is false for a value ParseBool does not accept.
func parseFlag(value string) (on, ok bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return false, true
	}

	on, err := strconv.ParseBool(value)
	return on, err == nil
}

// validSubnets reports whether a configured subnet list holds at least one CIDR block
// and nothing that is not one.
func validSubnets(subnets string) bool {
	blocks := 0
	for _, cidr := range strings.Split(subnets, ",") {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return false
		}
		blocks++
	}

	return blocks > 0
}

// CreateRealIPMiddleware creates a middleware that sets a http.Request's RemoteAddr
// to the results of parsing either the True-Client-IP, X-Real-IP or the X-Forwarded-For
// headers (in that order), for a request from a trusted source. A client can send all
// three, so this order suits only a proxy that overwrites them. Behind a proxy that
// appends to X-Forwarded-For and passes the others through, such as an AWS ALB, set
// real_ip.xff.rightmost.
//
// Options:
//   - real_ip.trusted.subnets: comma-separated list of CIDR blocks (e.g., "10.0.0.0/8,172.16.0.0/12")
//     Defaults to loopback, RFC 1918, CGNAT, link-local and IPv6 unique local addresses.
//     Each entry must be a CIDR block. Without real_ip.xff.rightmost, an entry that is not
//     one is skipped, and a list in which no block parses trusts every source.
//   - real_ip.trust_all: set to exactly "true" to trust all sources (insecure, use with caution)
//   - real_ip.xff.rightmost: set to a value that strconv.ParseBool reads as true ("true",
//     "1", "True") to read only X-Forwarded-For, as described below.
//
// With real_ip.xff.rightmost, the lines of X-Forwarded-For are read in order as one list,
// which is right only when each proxy puts its entry at the end of that list. The list is
// read from the right, and the first entry outside the trusted subnets is used: the
// address the outermost trusted proxy saw. An entry inside the trusted subnets counts as
// a proxy and is skipped; with real_ip.trust_all none is skipped. The default subnets
// count every private address as a proxy, so a client that reaches the proxy from a
// private address (a VPN, a peered network, an L4 hop that does not append) can choose
// the result. List only the proxies that append to X-Forwarded-For, and the peer itself:
// behind an AWS ALB and nginx on loopback, the ALB subnets, 127.0.0.0/8 and ::1/128.
//
// An entry is an IP address, alone or with a port, and may be in brackets
// ("203.0.113.7:51234", "[2001:db8::7]:443"). When every entry is trusted, the leftmost
// is used. An entry that is not an address ends the walk, and the valid entry to its
// right, if any, is used. RemoteAddr gets the address in canonical form, without a port.
//
// A configuration error does not fall back to the default order. When
// real_ip.xff.rightmost has a value strconv.ParseBool does not accept, or is on without
// real_ip.trust_all and with a subnet list that holds an entry that is not a CIDR block
// or holds no block, this returns nil and the router fails to load.
func CreateRealIPMiddleware(options map[string]string) func(http.Handler) http.Handler {
	rightmost, ok := parseFlag(options[optionXFFRightmost])
	if !ok {
		return nil
	}

	var trustedSubnets []*net.IPNet

	// Check for explicit trust_all option
	if options[optionTrustAll] == "true" {
		trustedSubnets = nil // nil means trust all in shouldTrust
	} else {
		subnetsStr := getOption(options, optionTrustedSubnets, legacyTrustedSubnets)
		if subnetsStr == "" {
			subnetsStr = defaultTrustedSubnets
		} else if rightmost && !validSubnets(subnetsStr) {
			return nil
		}
		trustedSubnets = parseTrustedSubnets(subnetsStr)
	}

	trustAll := options[optionTrustAll] == "true"

	extract := extractRealIP
	if rightmost {
		extract = func(r *http.Request) string {
			return rightmostUntrustedIP(r.Header, trustedSubnets)
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if trustAll || shouldTrust(r.RemoteAddr, trustedSubnets) {
				if rip := extract(r); rip != "" {
					r.RemoteAddr = rip
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// parseTrustedSubnets parses comma-separated CIDR blocks
func parseTrustedSubnets(subnets string) []*net.IPNet {
	if subnets == "" {
		return nil
	}

	cidrs := strings.Split(subnets, ",")
	var networks []*net.IPNet

	for _, cidr := range cidrs {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}

		_, network, err := net.ParseCIDR(cidr)
		if err == nil {
			networks = append(networks, network)
		}
	}

	return networks
}

// shouldTrust checks if the remote address is in a trusted subnet
func shouldTrust(remoteAddr string, trustedSubnets []*net.IPNet) bool {
	if len(trustedSubnets) == 0 {
		return true
	}

	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}

	return inSubnets(ip, trustedSubnets)
}

// extractRealIP extracts the real IP from headers
func extractRealIP(r *http.Request) string {
	var ip string

	if tcip := r.Header.Get(trueClientIP); tcip != "" {
		ip = tcip
	} else if xrip := r.Header.Get(xRealIP); xrip != "" {
		ip = xrip
	} else if xff := r.Header.Get(xForwardedFor); xff != "" {
		ip, _, _ = strings.Cut(xff, ",")
		ip = strings.TrimSpace(ip)
	}

	if ip == "" || net.ParseIP(ip) == nil {
		return ""
	}

	return ip
}

// rightmostUntrustedIP walks the X-Forwarded-For entries from the right, last line
// first, and reads nothing left of the entry it stops at. It returns the first entry
// outside the trusted subnets, the leftmost entry when every entry is trusted, or, at
// an entry that is not an address, the valid entry to its right. It returns "" when no
// entry it reached is valid. The address is returned in canonical form, without a port.
func rightmostUntrustedIP(header http.Header, trustedSubnets []*net.IPNet) string {
	lines := header.Values(xForwardedFor)

	var last net.IP
	for i := len(lines) - 1; i >= 0; i-- {
		rest := lines[i]
		for rest != "" {
			entry := rest
			rest = ""
			if comma := strings.LastIndexByte(entry, ','); comma >= 0 {
				entry, rest = entry[comma+1:], entry[:comma]
			}

			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}

			ip := parseXFFEntry(entry)
			if ip == nil {
				return ipString(last)
			}
			if !inSubnets(ip, trustedSubnets) {
				return ip.String()
			}
			last = ip
		}
	}

	return ipString(last)
}

// parseXFFEntry parses an X-Forwarded-For entry: an IP address, alone or with a port,
// that may be in brackets (the form an IPv6 address takes with a port). It returns nil
// for anything else, including an address with a zone.
func parseXFFEntry(entry string) net.IP {
	if ip := net.ParseIP(entry); ip != nil {
		return ip
	}

	host, port, err := net.SplitHostPort(entry)
	switch {
	case err == nil:
		if _, portErr := strconv.ParseUint(port, 10, 16); portErr != nil {
			return nil
		}
	case strings.HasPrefix(entry, "[") && strings.HasSuffix(entry, "]"):
		host = entry[1 : len(entry)-1]
	default:
		return nil
	}

	return net.ParseIP(host)
}

// ipString returns ip in canonical form, or "" when ip is nil.
func ipString(ip net.IP) string {
	if ip == nil {
		return ""
	}

	return ip.String()
}

// inSubnets reports whether ip is in one of the subnets. Unlike shouldTrust,
// it treats an empty list as containing nothing.
func inSubnets(ip net.IP, subnets []*net.IPNet) bool {
	for _, network := range subnets {
		if network.Contains(ip) {
			return true
		}
	}

	return false
}
