package httpx

import (
	"math"
	"strconv"
	"strings"
)

// Supported content-encoding names served by this application.
const (
	EncodingBrotli = "br"
	EncodingGzip   = "gzip"
)

// NegotiateEncoding picks the client's preferred encoding from Accept-Encoding.
//
// supported lists the server's encodings in server preference order; the first
// one the client accepts (q>0) wins. A missing header, or one where every
// candidate is excluded with q=0, yields "" meaning "serve identity".
//
// "*" is honored as a wildcard for encodings that were not mentioned (and not
// explicitly excluded). Names are matched case-insensitively per RFC 9110.
func NegotiateEncoding(acceptEncoding string, supported ...string) string {
	if acceptEncoding == "" {
		return ""
	}
	brState, gzipState, starState := parseAcceptEncoding(acceptEncoding)
	for _, encoding := range supported {
		key := strings.TrimSpace(encoding)
		if key == "" {
			continue
		}
		var state int8
		switch {
		case strings.EqualFold(key, EncodingBrotli):
			state = brState
		case strings.EqualFold(key, EncodingGzip):
			state = gzipState
		default:
			state = lookupAcceptEncoding(acceptEncoding, key)
		}
		if state > 0 {
			return encoding
		}
		if state < 0 {
			continue
		}
		if starState > 0 {
			return encoding
		}
	}
	return ""
}

// parseAcceptEncoding scans header without heap allocations and returns state
// codes for br, gzip, and "*" (0 = absent, 1 = allowed with q>0, -1 = excluded with q=0).
func parseAcceptEncoding(header string) (brState, gzipState, starState int8) {
	for header != "" {
		part := header
		if comma := strings.IndexByte(header, ','); comma >= 0 {
			part = header[:comma]
			header = header[comma+1:]
		} else {
			header = ""
		}
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, quality := part, 1.0
		if separator := strings.IndexByte(part, ';'); separator >= 0 {
			name = strings.TrimSpace(part[:separator])
			quality = parseQuality(part[separator+1:])
		}
		if name == "" {
			continue
		}
		var state int8 = -1
		if quality > 0 {
			state = 1
		}
		switch {
		case name == "*":
			starState = state
		case strings.EqualFold(name, EncodingBrotli):
			brState = state
		case strings.EqualFold(name, EncodingGzip):
			gzipState = state
		}
	}
	return brState, gzipState, starState
}

func lookupAcceptEncoding(header, target string) int8 {
	var state int8
	for header != "" {
		part := header
		if comma := strings.IndexByte(header, ','); comma >= 0 {
			part = header[:comma]
			header = header[comma+1:]
		} else {
			header = ""
		}
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, quality := part, 1.0
		if separator := strings.IndexByte(part, ';'); separator >= 0 {
			name = strings.TrimSpace(part[:separator])
			quality = parseQuality(part[separator+1:])
		}
		if strings.EqualFold(name, target) {
			if quality > 0 {
				state = 1
			} else {
				state = -1
			}
		}
	}
	return state
}

func parseQuality(parameter string) float64 {
	for parameter != "" {
		raw := parameter
		if semi := strings.IndexByte(parameter, ';'); semi >= 0 {
			raw = parameter[:semi]
			parameter = parameter[semi+1:]
		} else {
			parameter = ""
		}
		eq := strings.IndexByte(raw, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(raw[:eq])
		if !strings.EqualFold(key, "q") {
			continue
		}
		valStr := strings.TrimSpace(raw[eq+1:])
		if valStr == "" {
			return 0
		}
		value, err := strconv.ParseFloat(valStr, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
			return 0
		}
		return value
	}
	return 1.0
}
