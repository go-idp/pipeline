package step

import (
	"net/url"
	"regexp"
	"strings"
)

// engineFallbackPasswordPattern masks the password of an engine URI that
// net/url cannot parse (for example a password containing a raw `/` or an
// invalid `%` escape). It matches `<scheme>://<user>:<password>@`, taking the
// last `@` for the userinfo terminator (RFC 3986, same as net/url) so a
// password that itself contains `@` is masked as a whole.
var engineFallbackPasswordPattern = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.\-]*://[^:@/]*:)(.*)@`)

// redactEngine returns the engine URI with its password (the userinfo secret)
// replaced by `***`, keeping scheme, user, host and port intact. It is used
// everywhere an engine is logged or embedded in an error, so credentials such
// as the agent client_secret never reach the deployment logs.
//
// Behaviour:
//   - non-URL engines ("host", "docker", "") are returned unchanged;
//   - URLs without a password are returned unchanged;
//   - URLs with a password only have the password masked, e.g.
//     `idps://client-id:client-secret@agent:443` ->
//     `idps://client-id:***@agent:443`; the ssh `private_key` engine (password
//     is a base64 private key) is masked the same way;
//   - when net/url fails to parse the engine, a regex fallback masks the text
//     between `://` and the last `@`, so malformed/escaped passwords (raw `@`,
//     `:`, `/`, `%`) are still redacted.
func redactEngine(engine string) string {
	if engine == "" {
		return engine
	}

	u, err := url.Parse(engine)
	if err != nil {
		return redactEngineFallback(engine)
	}

	// Not a URL (e.g. "host", "docker") or no userinfo => nothing secret.
	if u.Scheme == "" || u.User == nil {
		return engine
	}

	// User without a password, e.g. `ssh://user@host:22` => unchanged.
	if _, ok := u.User.Password(); !ok {
		return engine
	}

	return redactEngineText(engine)
}

// redactEngineText masks the password in the raw engine text. It works on the
// original string (instead of re-serializing the parsed URL) so the scheme,
// user, host, port and any escaping are preserved byte for byte.
func redactEngineText(engine string) string {
	schemeEnd := strings.Index(engine, "://")
	if schemeEnd < 0 {
		return redactEngineFallback(engine)
	}

	prefix := engine[:schemeEnd+3]
	rest := engine[len(prefix):]

	// userinfo ends at the last '@' (a password may contain '@').
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return engine
	}

	userinfo := rest[:at]
	colon := strings.Index(userinfo, ":")
	if colon < 0 {
		return engine
	}

	return prefix + userinfo[:colon] + ":***" + rest[at:]
}

// redactEngineFallback is the regex fallback for engines net/url rejects. It
// must never return the original password: if the pattern matches, the segment
// after the user colon is replaced; otherwise the engine is returned as-is
// (there is no `://...@` credential shape to mask).
func redactEngineFallback(engine string) string {
	if engineFallbackPasswordPattern.MatchString(engine) {
		return engineFallbackPasswordPattern.ReplaceAllString(engine, "${1}***@")
	}

	return engine
}
