// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"cmp"
	"errors"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
	boltconfig "github.com/neo4j/neo4j-go-driver/v6/neo4j/config"
)

var errNeo4jURI = errors.New("invalid Neo4j connection URI")

// Resolve only configuration fields the selected URI actually uses. This
// lets an environment or flag URI replace a YAML database or credential pair
// even when the old YAML value references an unset environment variable.
func (db *Database) selectNeo4jURIFields(priority source) {
	u, err := url.Parse(db.DSN)
	if err != nil || !isNeo4jScheme(u.Scheme) {
		return
	}
	if u.User != nil {
		db.User, db.Password = "", ""
	}
	if priority > fromYAML && u.Scheme != "bolt+unix" && u.Path != "" && u.Path != "/" {
		db.Name = ""
	}
}

func isNeo4jScheme(scheme string) bool {
	switch scheme {
	case "neo4j", "neo4j+s", "neo4j+ssc", "bolt", "bolt+s", "bolt+ssc", "bolt+unix":
		return true
	default:
		return false
	}
}

// OpenNeo4j constructs a caller-owned driver without dialing a server. Pass
// credentials to the authentication manager separately from the routing URI.
func OpenNeo4j(db Database) (bolt.Driver, string, error) {
	if !strings.EqualFold(db.Driver, Neo4jDriver) || db.Host != "" || db.Port != 0 || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 {
		return nil, "", errors.New("configure the Neo4j host, TLS and routing parameters in the connection URI")
	}
	if db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return nil, "", errors.New("Neo4j connection timeout and pool size must be nonnegative")
	}
	u, err := url.Parse(db.DSN)
	if err != nil || !isNeo4jScheme(u.Scheme) || u.Opaque != "" || u.Fragment != "" {
		return nil, "", errNeo4jURI
	}
	database, err := neo4jAddress(u, db.Name)
	if err != nil {
		return nil, "", err
	}
	user, password := db.User, db.Password
	if u.User != nil {
		user = u.User.Username()
		password, _ = u.User.Password()
		u.User = nil
		if user == "" {
			return nil, "", errors.New("Neo4j URI credentials require a username")
		}
	}
	token := bolt.NoAuth()
	if user != "" {
		token = bolt.BasicAuth(user, password, "")
	} else if password != "" {
		return nil, "", errors.New("Neo4j password requires a username")
	}
	driver, err := bolt.NewDriver(u.String(), token, func(c *boltconfig.Config) {
		c.MaxConnectionPoolSize = orInt(db.MaxOpenConns, defaultMaxOpenConns)
		c.SocketConnectTimeout = cmp.Or(db.ConnectTimeout, defaultConnectTimeout)
		c.ConnectionAcquisitionTimeout = c.SocketConnectTimeout
		c.DisableAutoCommitRetries = true
		c.TelemetryDisabled = true
	})
	if err != nil {
		return nil, "", errNeo4jURI
	}
	return driver, database, nil
}

// The official TCP driver selects the database on the session. Remove the
// CLI's optional /database component before constructing the routing target.
// For bolt+unix the path is the socket and database.name selects the database.
func neo4jAddress(u *url.URL, name string) (string, error) {
	if u.Scheme == "bolt+unix" {
		if u.Host != "" || u.User != nil || !path.IsAbs(u.Path) || strings.IndexFunc(u.Path, unicode.IsControl) >= 0 || u.RawQuery != "" {
			return "", errNeo4jURI
		}
	} else {
		if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") {
			return "", errNeo4jURI
		}
		if port := u.Port(); port != "" {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 {
				return "", errNeo4jURI
			}
		}
		if d := strings.TrimPrefix(u.Path, "/"); d != "" {
			if name != "" && name != d {
				return "", errors.New("Neo4j URI and database.name select different databases")
			}
			name = d
		}
		u.Path, u.RawPath = "", ""
	}
	if name == "" || !utf8.ValidString(name) || strings.TrimSpace(name) != name || strings.ContainsAny(name, `/\`) || strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.EqualFold(name, "system") {
		return "", errors.New("select an explicit Neo4j application database in the URI or database.name")
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return "", errNeo4jURI
	}
	return name, nil
}
