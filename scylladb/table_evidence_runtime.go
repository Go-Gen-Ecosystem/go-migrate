// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"encoding/binary"
	"reflect"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/cqldescribe"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// The runtime schema must independently reproduce the raw UUID and shape. All
// options are closed and default-only; an unknown option is not harmless text.
func runtimeTableMatches(text, keyspace string, e tableEvidence) bool {
	body, p, ok := cqldescribe.TableBody(text, keyspace, e.Name)
	if !ok {
		return false
	}
	compiled, err := cqlschema.Compile([]byte("CREATE TABLE runtime_table "+body), reserved)
	if err != nil {
		return false
	}
	compiled.Name = e.Name
	if !e.matches(compiled) || !p.Take("WITH") {
		return false
	}
	seen := make(map[string]bool)
	for {
		if p.Pos >= len(p.Tokens) || p.Tokens[p.Pos].Kind != 'w' {
			return false
		}
		key := strings.ToLower(p.Tokens[p.Pos].Text)
		p.Pos++
		if seen[key] {
			return false
		}
		seen[key] = true
		if key == "clustering" {
			if len(compiled.ClusteringKey) == 0 || !p.Take("ORDER") || !p.Take("BY") || !p.Take("(") {
				return false
			}
			for i, name := range compiled.ClusteringKey {
				if i > 0 && !p.Take(",") {
					return false
				}
				if !p.Identifier(name) || !p.Take("ASC") {
					return false
				}
			}
			if !p.Take(")") {
				return false
			}
		} else {
			if !p.Take("=") {
				return false
			}
			start := p.Pos
			if !p.OptionValue() {
				return false
			}
			if !defaultTableOption(key, p.Tokens[start:p.Pos], e.ID) {
				return false
			}
		}
		if !p.Take("AND") {
			break
		}
	}
	for _, required := range []string{"id", "bloom_filter_fp_chance", "caching", "comment", "compaction", "compression", "crc_check_chance", "default_time_to_live", "gc_grace_seconds", "max_index_interval", "memtable_flush_period_in_ms", "min_index_interval", "speculative_retry", "tombstone_gc"} {
		if !seen[required] {
			return false
		}
	}
	return (len(compiled.ClusteringKey) == 0 || seen["clustering"]) && p.Done()
}

func defaultTableOption(key string, value []cqldescribe.Token, id string) bool {
	switch key {
	case "id":
		return cqldescribe.SingleToken(value, 'w', id)
	case "comment":
		return cqldescribe.SingleToken(value, 's', "")
	case "default_time_to_live", "memtable_flush_period_in_ms":
		return cqldescribe.SingleToken(value, 'w', "0")
	case "gc_grace_seconds":
		return cqldescribe.SingleToken(value, 'w', "864000")
	case "max_index_interval":
		return cqldescribe.SingleToken(value, 'w', "2048")
	case "min_index_interval":
		return cqldescribe.SingleToken(value, 'w', "128")
	case "crc_check_chance":
		return cqldescribe.SingleToken(value, 'w', "1")
	case "bloom_filter_fp_chance":
		return len(value) == 3 && cqldescribe.SingleToken(value[:1], 'w', "0") && cqldescribe.SingleToken(value[1:2], 'p', ".") && cqldescribe.SingleToken(value[2:], 'w', "01")
	case "speculative_retry":
		return cqldescribe.SingleToken(value, 's', "99.0PERCENTILE")
	case "caching":
		return matchesStringMap(value, map[string]string{"keys": "ALL", "rows_per_partition": "ALL"})
	case "compaction":
		return matchesStringMap(value, map[string]string{"class": "SizeTieredCompactionStrategy"})
	case "compression":
		return matchesStringMap(value, map[string]string{"sstable_compression": "org.apache.cassandra.io.compress.LZ4Compressor"})
	case "tombstone_gc":
		return matchesStringMap(value, map[string]string{"mode": "timeout", "propagation_delay_in_seconds": "3600"})
	case "extensions":
		return matchesStringMap(value, map[string]string{})
	default:
		return false
	}
}
func matchesStringMap(value []cqldescribe.Token, want map[string]string) bool {
	got, ok := cqldescribe.StringMap(value)
	return ok && reflect.DeepEqual(got, want)
}

// Raw system_schema options are checked independently of the runtime descriptor.
func defaultRawTableOptions(row map[string]any) bool {
	for key, want := range map[string]float64{"bloom_filter_fp_chance": .01, "crc_check_chance": 1, "read_repair_chance": 0, "dclocal_read_repair_chance": 0} {
		actual, ok := row[key].(float64)
		if !ok || actual != want {
			return false
		}
	}
	for key, want := range map[string]int{"max_index_interval": 2048, "memtable_flush_period_in_ms": 0, "min_index_interval": 128} {
		if !integerEquals(row[key], want) {
			return false
		}
	}
	if row["speculative_retry"] != "99.0PERCENTILE" {
		return false
	}
	for key, want := range map[string]map[string]string{
		"caching":     {"keys": "ALL", "rows_per_partition": "ALL"},
		"compaction":  {"class": "SizeTieredCompactionStrategy"},
		"compression": {"sstable_compression": "org.apache.cassandra.io.compress.LZ4Compressor"},
	} {
		got, ok := row[key].(map[string]string)
		if !ok || !reflect.DeepEqual(got, want) {
			return false
		}
	}
	extensions, ok := row["extensions"].(map[string][]byte)
	if !ok || len(extensions) != 1 {
		return false
	}
	return defaultTombstoneExtension(extensions["tombstone_gc"])
}

// ScyllaDB serializes this extension as a little-endian count and length-framed
// string pairs. Decode only its bounded two-field default; never trust byte
// searches or ignore unknown extension keys/options.
func defaultTombstoneExtension(data []byte) bool {
	if len(data) < 4 || len(data) > 1024 || binary.LittleEndian.Uint32(data[:4]) != 2 {
		return false
	}
	pos := 4
	read := func() (string, bool) {
		if len(data)-pos < 4 {
			return "", false
		}
		n := binary.LittleEndian.Uint32(data[pos : pos+4])
		pos += 4
		if n > 128 || uint32(len(data)-pos) < n {
			return "", false
		}
		value := string(data[pos : pos+int(n)])
		pos += int(n)
		return value, true
	}
	values := make(map[string]string, 2)
	for range 2 {
		key, kok := read()
		value, vok := read()
		if !kok || !vok {
			return false
		}
		if _, duplicate := values[key]; duplicate {
			return false
		}
		values[key] = value
	}
	return pos == len(data) && values["mode"] == "timeout" && values["propagation_delay_in_seconds"] == "3600"
}
