package sftptransport

import (
	"crypto/fips140"
	"crypto/md5" // #nosec G501 -- Required for legacy Digest outside FIPS builds and runtime modes.
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"net/url"
	"strings"
)

func proxyAuthorization(headers []string, user *url.Userinfo, authority string) (string, error) {
	var best digestChallenge
	var sawDigest, sawBasic bool
	for _, header := range headers {
		for _, challenge := range parseChallenges(header) {
			switch challenge.scheme {
			case "basic":
				sawBasic = sawBasic || !challenge.invalid
			case "digest":
				sawDigest = true
				candidate := selectDigest(challenge)
				if candidate.strength > best.strength {
					best = candidate
				}
			}
		}
	}
	if best.strength != 0 {
		return best.authorization(user, authority, rand.Text()), nil
	}
	if sawDigest {
		return "", operationError("proxy authentication", errors.New("no permitted Digest challenge"))
	}
	if sawBasic && !strings.Contains(user.Username(), ":") {
		password, _ := user.Password()
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)), nil
	}
	return "", operationError("proxy authentication", errors.New("no usable authentication challenge"))
}

type authChallenge struct {
	scheme  string
	params  map[string]string
	invalid bool
}

func parseChallenges(header string) []authChallenge {
	var challenges []authChallenge
	for _, part := range splitChallenges(header) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		nameEnd := strings.IndexAny(part, " \t=")
		if nameEnd < 0 {
			nameEnd = len(part)
		}
		name, rest := part[:nameEnd], strings.TrimSpace(part[nameEnd:])
		if !strings.HasPrefix(rest, "=") {
			challenges = append(challenges, authChallenge{
				scheme: strings.ToLower(name), params: make(map[string]string),
			})
			part = rest
		}
		if len(challenges) > 0 && part != "" {
			current := &challenges[len(challenges)-1]
			key, raw, ok := strings.Cut(part, "=")
			key = strings.ToLower(strings.TrimSpace(key))
			value, valid := authParam(strings.TrimSpace(raw))
			_, duplicate := current.params[key]
			if !ok || key == "" || !valid || duplicate {
				current.invalid = true
			} else {
				current.params[key] = value
			}
		}
	}
	return challenges
}

// A quoted Digest parameter may itself contain commas and escaped quotes.
func splitChallenges(header string) []string {
	var parts []string
	var quoted, escaped bool
	start := 0
	for i, c := range header {
		switch {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case !quoted && c == ',':
			parts = append(parts, header[start:i])
			start = i + 1
		}
	}
	return append(parts, header[start:])
}

func authParam(raw string) (string, bool) {
	if !strings.HasPrefix(raw, `"`) {
		return raw, raw != "" && !strings.ContainsAny(raw, " \t\"")
	}
	var value strings.Builder
	for i := 1; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			return value.String(), i == len(raw)-1
		case '\\':
			i++
			if i == len(raw) {
				return "", false
			}
		}
		value.WriteByte(raw[i])
	}
	return "", false
}

type digestChallenge struct {
	params    map[string]string
	algorithm string
	newHash   func() hash.Hash
	strength  int
	session   bool
	qop       string
}

func selectDigest(challenge authChallenge) digestChallenge {
	params := challenge.params
	if _, ok := params["realm"]; challenge.invalid || !ok || params["nonce"] == "" {
		return digestChallenge{}
	}
	algorithm := strings.ToUpper(params["algorithm"])
	if algorithm == "" {
		algorithm = "MD5" // RFC 7616's default for an omitted algorithm.
	}
	base, session := strings.CutSuffix(algorithm, "-SESS")
	var newHash func() hash.Hash
	var strength int
	switch base {
	case "MD5":
		if fipsBuild || fips140.Enabled() {
			return digestChallenge{}
		}
		newHash, strength = md5.New, 1 // #nosec G401 -- Only negotiated under the non-FIPS policy above.
	case "SHA-256":
		newHash, strength = sha256.New, 2
	case "SHA-512-256":
		newHash, strength = sha512.New512_256, 3
	default:
		return digestChallenge{}
	}
	if session {
		base += "-sess"
	}
	var qop string
	if offered, ok := params["qop"]; ok {
		for token := range strings.SplitSeq(offered, ",") {
			switch strings.ToLower(strings.TrimSpace(token)) {
			case "auth":
				qop = "auth"
			case "auth-int":
				if qop == "" {
					qop = "auth-int"
				}
			}
		}
		if qop == "" {
			return digestChallenge{}
		}
	}
	return digestChallenge{params: params, algorithm: base, newHash: newHash, strength: strength, session: session, qop: qop}
}

func (d digestChallenge) authorization(user *url.Userinfo, authority, clientNonce string) string {
	username, realm, nonce := user.Username(), d.params["realm"], d.params["nonce"]
	password, _ := user.Password()
	ha1 := d.sum(username + ":" + realm + ":" + password)
	if d.session {
		ha1 = d.sum(ha1 + ":" + nonce + ":" + clientNonce)
	}
	request := "CONNECT:" + authority
	if d.qop == "auth-int" {
		request += ":" + d.sum("")
	}
	response := ha1 + ":" + nonce + ":"
	const count = "00000001"
	if d.qop != "" {
		response += count + ":" + clientNonce + ":" + d.qop + ":"
	}
	userhash := strings.EqualFold(d.params["userhash"], "true")
	if userhash {
		username = d.sum(username + ":" + realm)
	}
	fields := []string{
		"username=" + quoteAuth(username), "realm=" + quoteAuth(realm), "nonce=" + quoteAuth(nonce),
		"uri=" + quoteAuth(authority), "response=" + quoteAuth(d.sum(response+d.sum(request))), "algorithm=" + d.algorithm,
	}
	if opaque, ok := d.params["opaque"]; ok {
		fields = append(fields, "opaque="+quoteAuth(opaque))
	}
	if userhash {
		fields = append(fields, "userhash=true")
	}
	if d.qop != "" {
		fields = append(fields, "qop="+d.qop, "nc="+count)
	}
	if d.qop != "" || d.session {
		fields = append(fields, "cnonce="+quoteAuth(clientNonce))
	}
	return "Digest " + strings.Join(fields, ", ")
}

func quoteAuth(s string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
	return `"` + escaped + `"`
}

func (d digestChallenge) sum(input string) string {
	h := d.newHash()
	_, _ = h.Write([]byte(input)) // Selected algorithms may be written under the active crypto policy.
	return hex.EncodeToString(h.Sum(nil))
}
