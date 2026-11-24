// Package ingestsig signs and checks requests that a game server sends to
// the dashboard's ingest API. The API and the simulator (cmd/simulator) both
// use it, so they can never disagree about the format.
//
// Every request carries three headers:
//
//	X-Server-Id: 1             the dashboard's id for this game server
//	X-Timestamp: 1763935200    Unix time in seconds when the request was signed
//	X-Signature: v1=<hex>      HMAC-SHA256 of "<server id>.<timestamp>.<body>"
//
// The key is the server's ingest key: a 64-character hex string, used as is
// (its ASCII bytes) as the HMAC key. A Lua or JavaScript script on the game
// server can sign the same way with any HMAC-SHA256 function:
//
//	signature = "v1=" .. hex(hmac_sha256(key, server_id .. "." .. timestamp .. "." .. body))
//
// The body is signed byte for byte, so the script must send exactly the bytes
// it signed (sign after encoding the JSON, never re-encode it).
package ingestsig

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

const (
	HeaderServerID  = "X-Server-Id"
	HeaderTimestamp = "X-Timestamp"
	HeaderSignature = "X-Signature"

	// The scheme version written in front of the signature. A future format
	// gets a new prefix instead of silently changing this one.
	version = "v1="

	// The smallest master key DeriveKey accepts.
	MinMasterKeyLength = 32
)

// DeriveKey returns the ingest key of one game server: HMAC-SHA256 of the
// server id and key version under the dashboard's master key, as 64 hex
// characters.
//
// Nothing secret is stored in the database: the API derives the key again on
// every request. Bumping keyVersion (cmd/ingestkey -rotate) gives the server
// a new key and makes the old one useless at once.
func DeriveKey(masterKey string, serverID, keyVersion int) string {
	mac := hmac.New(sha256.New, []byte(masterKey))
	fmt.Fprintf(mac, "gta-dashboard/ingest/v1/server/%d/key/%d", serverID, keyVersion)
	return hex.EncodeToString(mac.Sum(nil))
}

func mac(key string, serverID int, timestamp int64, body []byte) []byte {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(strconv.Itoa(serverID)))
	m.Write([]byte{'.'})
	m.Write([]byte(strconv.FormatInt(timestamp, 10)))
	m.Write([]byte{'.'})
	m.Write(body)
	return m.Sum(nil)
}

// Sign returns the X-Signature value for one request.
func Sign(key string, serverID int, timestamp int64, body []byte) string {
	return version + hex.EncodeToString(mac(key, serverID, timestamp, body))
}

// Verify reports whether signature is valid for this request. The
// comparison takes the same time whatever the signature contains, so timing
// reveals nothing about the correct value.
func Verify(key string, serverID int, timestamp int64, body []byte, signature string) bool {
	got, ok := strings.CutPrefix(signature, version)
	if !ok {
		return false
	}
	gotBytes, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	return hmac.Equal(gotBytes, mac(key, serverID, timestamp, body))
}
