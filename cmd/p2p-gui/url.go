package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

const defaultSignalPort = "8080"

// EnsurePort appends defaultPort when hostPort omits a port (matching CLI).
func EnsurePort(hostPort, defaultPort string) string {
	hostPort = strings.TrimSpace(hostPort)
	if hostPort == "" || defaultPort == "" {
		return hostPort
	}
	if _, _, err := net.SplitHostPort(hostPort); err == nil {
		return hostPort
	}
	if strings.Contains(hostPort, ":") && !strings.HasPrefix(hostPort, "[") {
		return "[" + hostPort + "]:" + defaultPort
	}
	return hostPort + ":" + defaultPort
}

// ParseP2PURL parses `p2p://[user:secret@|secret@]host[:port]/room[?token=...&tls=1&stun=...&insecure=1&tls_name=...]`.
func ParseP2PURL(rawInput string, base ConnConfig) (ConnConfig, error) {
	raw := strings.TrimSpace(rawInput)
	if raw == "" {
		return base, errors.New("链接不能为空")
	}
	if len(raw) < 6 || !strings.EqualFold(raw[:6], "p2p://") {
		return base, errors.New("链接必须以 p2p:// 开头")
	}
	// Preserve original scheme normalized to lowercase so net/url parses consistently.
	u, err := url.Parse("p2p://" + raw[6:])
	if err != nil {
		return base, fmt.Errorf("链接格式无效：%w", err)
	}
	if strings.TrimSpace(u.Host) == "" {
		return base, errors.New("链接缺少服务器地址")
	}

	out := base
	out.ServerAddr = EnsurePort(u.Host, defaultSignalPort)
	pathRoom := strings.Trim(u.Path, "/")
	if pathRoom != "" {
		out.Room = pathRoom
	}

	if u.User != nil {
		uname := u.User.Username()
		pass, hasPass := u.User.Password()
		if hasPass {
			if uname != "" {
				out.AuthUser = uname
			}
			if pass != "" {
				out.AuthSecret = pass
			}
		} else if uname != "" {
			if pathRoom == "" && out.Room == "" {
				out.Room = uname
			} else {
				out.AuthSecret = uname
			}
		}
	}

	q := u.Query()
	if tok, ok := q["token"]; ok && len(tok) > 0 {
		out.Token = tok[0]
	}
	if stun, ok := q["stun"]; ok && len(stun) > 0 {
		out.STUNList = stun[0]
	}
	if tlsVals, ok := q["tls"]; ok && len(tlsVals) > 0 {
		out.TLS = isTruthy(tlsVals[0])
	}
	if ins, ok := q["insecure"]; ok && len(ins) > 0 {
		out.TLSInsecureSkipVerify = isTruthy(ins[0])
	} else if ins2, ok := q["tls_insecure"]; ok && len(ins2) > 0 {
		out.TLSInsecureSkipVerify = isTruthy(ins2[0])
	}
	if sni, ok := q["tls_name"]; ok && len(sni) > 0 {
		out.TLSServerName = sni[0]
	} else if sni2, ok := q["sni"]; ok && len(sni2) > 0 {
		out.TLSServerName = sni2[0]
	}

	out = NormalizeConnConfig(out)
	if out.Room == "" {
		return out, fmt.Errorf("链接缺少房间名（例如 p2p://%s/demo）", out.ServerAddr)
	}
	return out, nil
}

// FormatP2PURL formats ConnConfig into a shareable p2p:// URI compatible with CLI & Android.
func FormatP2PURL(cfg ConnConfig) string {
	cfg = NormalizeConnConfig(cfg)
	if !cfg.IsValid() {
		return ""
	}
	u := &url.URL{
		Scheme: "p2p",
		Host:   cfg.ServerAddr,
		Path:   "/" + cfg.Room,
	}
	if cfg.AuthUser != "" && cfg.AuthSecret != "" {
		u.User = url.UserPassword(cfg.AuthUser, cfg.AuthSecret)
	} else if cfg.AuthSecret != "" {
		u.User = url.User(cfg.AuthSecret)
	}
	q := url.Values{}
	if cfg.Token != "" {
		q.Set("token", cfg.Token)
	}
	if cfg.TLS {
		q.Set("tls", "1")
	}
	if cfg.TLSServerName != "" {
		q.Set("tls_name", cfg.TLSServerName)
	}
	if cfg.TLSInsecureSkipVerify {
		q.Set("insecure", "1")
	}
	if cfg.STUNList != "" {
		q.Set("stun", cfg.STUNList)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func isTruthy(v string) bool {
	v = strings.TrimSpace(strings.ToLower(v))
	return v == "1" || v == "true" || v == "yes"
}
