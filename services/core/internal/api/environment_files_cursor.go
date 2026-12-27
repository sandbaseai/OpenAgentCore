package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
)

// errEnvironmentFilePage reports every malformed, foreign or stale continuation
// with the official Files.list token error (HE-39).
var errEnvironmentFilePage = &fieldError{message: "Invalid file page token for this request"}

type environmentFileCursor struct {
	Version     int    `json:"v"`
	Binding     string `json:"b"`
	Fingerprint string `json:"f"`
	Offset      int    `json:"o"`
}

func environmentFilesDigest(value any) string {
	data, _ := json.Marshal(value)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func decodeEnvironmentFileCursor(token, binding string) (environmentFileCursor, error) {
	var cursor environmentFileCursor
	if len(token) > 1024 {
		return cursor, errEnvironmentFilePage
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return cursor, errEnvironmentFilePage
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cursor) != nil || decoder.Decode(new(any)) != io.EOF || cursor.Version != 1 || cursor.Binding != binding || len(cursor.Fingerprint) != 64 || cursor.Offset <= 0 {
		return environmentFileCursor{}, errEnvironmentFilePage
	}
	return cursor, nil
}

// environmentFilePage returns one page of a sorted listing and the token for
// the next page, if any. The token fingerprints the complete listing.
func environmentFilePage[T any](items []T, options environmentFileOptions) ([]T, *string, error) {
	fingerprint := environmentFilesDigest(items)
	start := 0
	if cursor := options.cursor; cursor != nil {
		if cursor.Fingerprint != fingerprint || cursor.Offset >= len(items) || cursor.Offset%options.limit != 0 {
			return nil, nil, errEnvironmentFilePage
		}
		start = cursor.Offset
	}
	end := min(start+options.limit, len(items))
	if end == len(items) {
		return items[start:end], nil, nil
	}
	data, _ := json.Marshal(environmentFileCursor{Version: 1, Binding: options.binding, Fingerprint: fingerprint, Offset: end})
	token := base64.RawURLEncoding.EncodeToString(data)
	return items[start:end], &token, nil
}
