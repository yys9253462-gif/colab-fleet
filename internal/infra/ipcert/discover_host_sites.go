package ipcert

import "strings"

type hostSite struct {
	http, boundIP, primary   bool
	named, matches, fallback bool
	root, challenge          string
}

func (s *hostSite) listen(addr, ip string) {
	switch addr {
	case ip + ":80", ip:
		s.boundIP, s.http = true, true
	case "_default_:80":
		s.primary, s.http = true, true
	case "80", "*:80", "0.0.0.0:80":
		s.http = true
	}
}
func (s *hostSite) names(names []string, ip string) {
	for _, name := range names {
		s.named = true
		switch name {
		case ip, ip + ":80":
			s.matches = true
		case "_", "", "*":
			s.fallback = true
		}
	}
}
func (s *hostSite) submit(offer func(string, int)) {
	if !s.http {
		return
	}
	rank := 6
	switch {
	case s.matches:
		rank = 0
	case s.boundIP && s.primary:
		rank = 2
	case s.primary:
		rank = 3
	case s.named && !s.fallback:
		return
	case s.boundIP:
		rank = 4
	}
	if s.challenge != "" {
		offer(s.challenge, rank)
	}
	if s.root != "" {
		offer(s.root, rank+1)
	}
}

// 仅从 http/server 的直接子级和明确匹配验证路径的 location 识别静态 root。
// 不解释变量、转义符、正则 location、include、Lua、rewrite 或代理规则。
func parseHostNginx(src, ip string, offer func(string, int)) {
	var site hostSite
	var depth, at, challenge int
	var listening, inHTTP bool
	var fields []string
	for i := 0; i < len(src); {
		ch := src[i]
		i++
		switch ch {
		case ' ', '\t', '\r', '\n':
			continue
		case '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		case '{':
			depth++
			if depth == 1 {
				inHTTP = len(fields) == 1 && fields[0] == "http"
			}
			if (depth == 1 || depth == 2 && inHTTP) && len(fields) == 1 && fields[0] == "server" {
				at = depth
				listening = false
				site = hostSite{}
			} else if at > 0 && depth == at+1 && len(fields) >= 2 && fields[0] == "location" &&
				(len(fields) == 2 || len(fields) == 3 && fields[1] == "^~") && strings.TrimSuffix(fields[len(fields)-1], "/") == "/.well-known/acme-challenge" {
				challenge = depth
			}
		case '}':
			if depth == 0 {
				return
			}
			if at == depth {
				if !listening {
					site.http = true
				}
				site.submit(offer)
				at = 0
			}
			if challenge == depth {
				challenge = 0
			}
			depth--
		case ';':
			if at != 0 && len(fields) >= 2 {
				if depth == at {
					switch fields[0] {
					case "listen":
						listening = true
						var listen hostSite
						listen.listen(fields[1], ip)
						for _, arg := range fields[2:] {
							switch arg {
							case "ssl", "proxy_protocol":
								listen.http = false
							case "default_server", "default":
								listen.primary = true
							}
						}
						if listen.http {
							site.http = true
							site.boundIP = site.boundIP || listen.boundIP
							site.primary = site.primary || listen.primary
						}
					case "server_name":
						site.names(fields[1:], ip)
					case "root":
						if len(fields) == 2 {
							site.root = fields[1]
						}
					}
				} else if depth == challenge && fields[0] == "root" && len(fields) == 2 {
					site.challenge = fields[1]
				}
			}
		default:
			start := i - 1
			if ch == '"' || ch == '\'' {
				start = i
				for i < len(src) && src[i] != ch {
					if src[i] == '\\' {
						i++
					}
					i++
				}
				if i >= len(src) {
					return
				}
				fields = append(fields, src[start:i])
				i++
			} else {
				for i < len(src) && !strings.ContainsRune(" \r\t\n;{}#\"'", rune(src[i])) {
					i++
				}
				fields = append(fields, src[start:i])
			}
			if len(fields) > 256 {
				return
			}
			continue
		}
		fields = fields[:0]
	}
}

func parseHostApache(src, ip string, offer func(string, int)) {
	var site hostSite
	depth, at := 0, 0
	for _, line := range strings.Split(src, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "<") {
			if !strings.HasSuffix(line, ">") {
				return
			}
			if strings.HasPrefix(line, "</") {
				if depth == 0 {
					return
				}
				if depth == at {
					if !strings.EqualFold(line, "</VirtualHost>") {
						return
					}
					site.submit(offer)
					at = 0
				}
				depth--
				continue
			}
			depth++
			fields := strings.Fields(line[1 : len(line)-1])
			if len(fields) > 1 && depth == 1 && strings.EqualFold(fields[0], "VirtualHost") {
				site = hostSite{}
				at = depth
				for _, addr := range fields[1:] {
					site.listen(addr, ip)
				}
			}
			continue
		}
		if at == 0 || depth != at {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch strings.ToLower(fields[0]) {
		case "servername", "serveralias":
			site.names(fields[1:], ip)
		case "documentroot":
			if len(fields) == 2 {
				site.root = strings.Trim(fields[1], "\"'")
			}
		}
	}
}

// Caddy 的裸主机名默认使用 HTTPS。仅考虑显式 HTTP 或 80 端口且不含匹配器的站点根。
func parseHostCaddy(src, ip string, offer func(string, int)) {
	var site hostSite
	depth := 0
	for _, line := range strings.Split(src, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "}" {
			if depth == 0 {
				return
			}
			depth--
			if depth == 0 {
				site.submit(offer)
			}
			continue
		}
		if strings.HasSuffix(line, "{") {
			if depth == 0 {
				site = hostSite{}
				for _, addr := range strings.Split(strings.TrimSuffix(line, "{"), ",") {
					switch strings.TrimSpace(addr) {
					case ip + ":80", "http://" + ip, "http://" + ip + ":80":
						site.http, site.matches = true, true
					case ":80", "http://", "http://:80", "http://0.0.0.0:80", "0.0.0.0:80":
						site.http, site.primary = true, true
					}
				}
			}
			depth++
			continue
		}
		if depth != 1 {
			continue
		}
		fields := strings.Fields(line)
		if (len(fields) == 2 || len(fields) == 3 && fields[1] == "*") && fields[0] == "root" {
			site.root = strings.Trim(fields[len(fields)-1], "\"")
		}
	}
}
