// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FirebirdDriver selects native Firebird table migrations and connections.
const FirebirdDriver = "firebird"

// ErrFirebirdConfig identifies invalid connection settings without including
// credentials, endpoint names, database paths or arbitrary query values.
var ErrFirebirdConfig = errors.New("invalid Firebird connection configuration; use an explicit firebird URI with a database alias or unambiguous absolute path")

// ErrFirebirdConnect identifies a sanitized dial, authentication, encryption or
// connection-profile failure, including failures opening pooled replacements.
var ErrFirebirdConnect = errors.New("cannot connect to Firebird with Srp256, required ChaCha wire encryption, UTF8 and SQL dialect 3")

var firebirdSecurityOptions = map[string]string{
	"auth_plugin_name": "Srp256", "auth_plugin_list": "Srp256", "charset": "UTF8",
	"wire_crypt": "required", "wire_crypt_plugin": "ChaCha64,ChaCha",
}

func firebirdSelected(driver, dsn string) bool {
	return strings.EqualFold(strings.TrimSpace(driver), FirebirdDriver) || inferDriver(dsn) == FirebirdDriver
}

// OpenFirebird opens a caller-owned pool and verifies the connection profile.
// Every replacement connection repeats that verification under ConnectTimeout.
// The URI alone selects the endpoint and database. A single /app component is
// a server alias, not a root-level file. File paths must be clean multi-component
// absolute POSIX paths or /C:/directory/file paths, using forward slashes.
func OpenFirebird(ctx context.Context, db Database) (*sql.DB, error) {
	if ctx == nil {
		return nil, ErrFirebirdConfig
	}
	dsn, err := firebirdDSN(db)
	if err != nil {
		return nil, err
	}
	connector, err := newFirebirdConnector(dsn, cmp.Or(db.ConnectTimeout, defaultConnectTimeout))
	if err != nil {
		return nil, err
	}
	pool := sql.OpenDB(connector)
	maxOpen := orInt(db.MaxOpenConns, defaultMaxOpenConns)
	pool.SetMaxOpenConns(maxOpen)
	pool.SetMaxIdleConns(maxOpen)
	pctx, cancel := context.WithTimeout(ctx, connector.timeout)
	defer cancel()
	err = pool.PingContext(pctx)
	if err == nil {
		err = firebirdContextError(pctx, nil)
	}
	if err != nil {
		_ = pool.Close()
		return nil, firebirdConnectError(pctx, err)
	}
	return pool, nil
}

func firebirdDSN(db Database) (string, error) {
	selected := strings.EqualFold(strings.TrimSpace(db.Driver), FirebirdDriver) || db.Driver == "" && inferDriver(db.DSN) == FirebirdDriver
	if !selected || db.Host != "" || db.Port != 0 || db.Name != "" || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 || db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return "", ErrFirebirdConfig
	}
	u, err := url.Parse(db.DSN)
	if err != nil || u.Scheme != "firebird" || u.Opaque != "" || u.Hostname() == "" || strings.Contains(db.DSN, "#") || u.ForceQuery || strings.HasSuffix(u.Host, ":") {
		return "", ErrFirebirdConfig
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") || strings.HasPrefix(u.Host, "[") && net.ParseIP(u.Hostname()) == nil || !validNativeTCPHost(u.Hostname()) {
		return "", ErrFirebirdConfig
	}
	port := uint64(3050)
	if u.Port() != "" {
		port, err = strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return "", ErrFirebirdConfig
		}
	}
	if !validFirebirdPath(u.Path) {
		return "", ErrFirebirdConfig
	}
	// Escaping a separator can disguise whether the driver selects an alias,
	// a POSIX path or a Windows drive. Reconstruct only an unambiguous target.
	if raw := strings.ToLower(u.RawPath); strings.Contains(raw, "%2f") || strings.Contains(raw, "%5c") || strings.Contains(raw, "%3a") {
		return "", ErrFirebirdConfig
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", ErrFirebirdConfig
	}
	for key, values := range q {
		want, ok := firebirdSecurityOptions[key]
		if !ok || len(values) != 1 || values[0] != want {
			return "", ErrFirebirdConfig
		}
	}
	user, password := db.User, db.Password
	if u.User != nil {
		user = u.User.Username()
		password, _ = u.User.Password()
	}
	if user == "" || password == "" || !utf8.ValidString(user) || !utf8.ValidString(password) || strings.IndexFunc(user, unicode.IsControl) >= 0 || strings.ContainsRune(password, 0) {
		return "", ErrFirebirdConfig
	}
	for key, value := range firebirdSecurityOptions {
		q.Set(key, value)
	}
	// Bound cancellation of a server-side wait as well as dial/auth reads.
	q.Set("cancel_hard_drop", "true")
	q.Set("cancel_hard_drop_grace", "1000")
	u.Host = net.JoinHostPort(u.Hostname(), strconv.FormatUint(port, 10))
	u.User, u.RawPath, u.RawQuery = url.UserPassword(user, password), "", q.Encode()
	return u.String(), nil
}

func validFirebirdPath(name string) bool {
	if len(name) < 2 || len(name) > 255 || name[0] != '/' || !utf8.ValidString(name) || path.Clean(name) != name ||
		strings.Contains(name, "//") || strings.ContainsRune(name, '\\') || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	if !strings.ContainsRune(name[1:], '/') {
		// parseDSN strips the initial slash in exactly this case. Keep this
		// form to ordinary aliases, excluding ambiguous /filename.fdb paths.
		for i, c := range []byte(name[1:]) {
			letter := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
			if !letter && c != '_' && (i == 0 || c != '-' && (c < '0' || c > '9')) {
				return false
			}
		}
		return len(name) <= 64
	}
	if strings.ContainsRune(name, ':') {
		// The driver removes the initial slash for a Windows drive path.
		return len(name) > 4 && name[2:4] == ":/" && (name[1] >= 'A' && name[1] <= 'Z' || name[1] >= 'a' && name[1] <= 'z') && !strings.ContainsRune(name[3:], ':')
	}
	return true
}
