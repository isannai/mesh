package station

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"sort"
	"strings"

	"github.com/isannai/mesh/pkg/engine/manifest"
)

// encodeEngineBody serializes a JSON engine body into the wire format declared
// by a route's EncodingSpec, returning the encoded bytes and the Content-Type
// to stamp on the forwarded request. Today only "multipart" is supported.
//
// This is the single point where params leave their JSON canonical form — it
// runs at the engine edge (queue submit), AFTER preset injection / run-mapping
// / extra_args have all done their work on the JSON. See
// docs/confirm/20260704/sd-img2img-queue-plan.md.
func encodeEngineBody(jsonBody []byte, enc *manifest.EncodingSpec) ([]byte, string, error) {
	if enc == nil || enc.Type != "multipart" {
		return nil, "", fmt.Errorf("unsupported encoding %q", encType(enc))
	}
	return encodeMultipart(jsonBody, enc.FileFields)
}

func encType(enc *manifest.EncodingSpec) string {
	if enc == nil {
		return ""
	}
	return enc.Type
}

// encodeMultipart transcodes a JSON object body into multipart/form-data.
// fileFields name keys whose (base64 or data: URL) string value becomes a file
// part, decoded to raw bytes; every other key becomes a text form field.
//
// A file field may also hold an array of such strings - several pictures for
// one request (a background and a person). They go out in the array's order as
// repeated "<key>[]" parts, the name sd.cpp's /v1/images/edits reads many
// pictures under; the engine tells them apart only by that order ("the first
// image", "the second image"), so the order is kept. A single string stays one
// "<key>" part as before. Any other value in a file field (a number, an object,
// an array holding something other than a non-empty string) is refused rather
// than dropped: dropping it sent the engine a request with no picture, which
// failed with a misleading "image required".
// Numbers/bools are stringified to their JSON literal. Keys are emitted in
// sorted order so the output is deterministic (testable). Returns the encoded
// body and the Content-Type header (carrying the boundary).
func encodeMultipart(jsonBody []byte, fileFields []string) ([]byte, string, error) {
	var m map[string]any
	if err := json.Unmarshal(jsonBody, &m); err != nil {
		return nil, "", fmt.Errorf("body is not a JSON object: %w", err)
	}
	isFile := make(map[string]bool, len(fileFields))
	for _, f := range fileFields {
		isFile[f] = true
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, k := range keys {
		v := m[k]
		if isFile[k] {
			switch fv := v.(type) {
			case nil:
				// absent file field → skip (optional mask, etc.)
			case string:
				if fv == "" {
					continue // empty file field → skip
				}
				if err := writeFilePart(mw, k, k+".png", fv); err != nil {
					return nil, "", err
				}
			case []any:
				for i, item := range fv {
					s, ok := item.(string)
					if !ok || s == "" {
						return nil, "", fmt.Errorf("file field %q: item %d is not a base64 file", k, i)
					}
					if err := writeFilePart(mw, k+"[]", fmt.Sprintf("%s-%d.png", k, i), s); err != nil {
						return nil, "", err
					}
				}
			default:
				return nil, "", fmt.Errorf("file field %q: want a base64 file or an array of them, got %T", k, v)
			}
			continue
		}
		if err := mw.WriteField(k, scalarString(v)); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// writeFilePart decodes one base64 file value and writes it as a file part.
func writeFilePart(mw *multipart.Writer, field, filename, value string) error {
	raw, err := decodeDataField(value)
	if err != nil {
		return fmt.Errorf("file field %q: %w", field, err)
	}
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		return err
	}
	_, err = fw.Write(raw)
	return err
}

// decodeDataField base64-decodes a file-field value, tolerating a `data:...;
// base64,` URL prefix.
func decodeDataField(s string) ([]byte, error) {
	if i := strings.Index(s, "base64,"); i >= 0 {
		s = s[i+len("base64,"):]
	}
	s = strings.TrimSpace(s)
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	// Fall back to URL-safe / unpadded encodings some clients emit.
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}

// scalarString renders a non-file value as a form-field string: strings pass
// through; everything else (number/bool/null/object) uses its JSON literal.
func scalarString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
