package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const SignatureHeader = "PayRail-Signature"

// Sign creates a timestamped HMAC-SHA256 signature over: timestamp + "." + body.
// The exact body bytes are signed, so receivers must verify before decoding JSON.
func Sign(secret string, timestamp time.Time, body []byte) string {
	unix := strconv.FormatInt(timestamp.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(unix + "."))
	_, _ = mac.Write(body)
	return fmt.Sprintf("t=%s,v1=%s", unix, hex.EncodeToString(mac.Sum(nil)))
}

// VerifySignature checks the HMAC and rejects timestamps outside tolerance.
// The constant-time comparison prevents timing-based signature guessing.
func VerifySignature(secret, header string, body []byte, tolerance time.Duration, now time.Time) bool {
	if tolerance <= 0 {
		return false
	}
	var timestamp string
	var signatures []string
	for _, field := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok {
			continue
		}
		switch key {
		case "t":
			timestamp = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || len(signatures) == 0 {
		return false
	}
	signedAt := time.Unix(unix, 0)
	if delta := now.Sub(signedAt); delta > tolerance || delta < -tolerance {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + "."))
	_, _ = mac.Write(body)
	expected := mac.Sum(nil)
	for _, candidate := range signatures {
		provided, err := hex.DecodeString(candidate)
		if err == nil && hmac.Equal(expected, provided) {
			return true
		}
	}
	return false
}
