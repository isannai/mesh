package station

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
)

// pictureFormName reports a multipart part that carries a picture to edit
// from: image (one picture, the old form), image[] (OpenAI, sd.cpp), and
// images / images[] (taken as the same).
func pictureFormName(name string) bool {
	switch name {
	case "image", "image[]", "images", "images[]":
		return true
	}
	return false
}

// normalizePictureParts rewrites a multipart edit body so sd.cpp reads every
// picture: sd.cpp reads image[] parts and falls back to one "image" part only
// when there is no image[], and it does not know "images". When the body has
// an images / images[] part, or image and image[] mixed, every picture part
// is renamed image[], in the order sent; the other parts are copied as they
// are, under the same boundary. Any other body comes back unchanged
// (changed=false).
func normalizePictureParts(contentType string, body []byte) (out []byte, changed bool) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return body, false
	}
	seen := map[string]bool{}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		if n := part.FormName(); pictureFormName(n) && part.FileName() != "" {
			seen[n] = true
		}
		part.Close()
	}
	mixed := seen["image"] && seen["image[]"]
	if !seen["images"] && !seen["images[]"] && !mixed {
		return body, false
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if mw.SetBoundary(params["boundary"]) != nil {
		return body, false
	}
	mr = multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return body, false // unreadable: leave it to the engine as before
		}
		h := textproto.MIMEHeader{}
		for k, v := range part.Header {
			h[k] = v
		}
		if pictureFormName(part.FormName()) && part.FileName() != "" {
			h.Set("Content-Disposition", mime.FormatMediaType("form-data",
				map[string]string{"name": "image[]", "filename": part.FileName()}))
		}
		pw, err := mw.CreatePart(h)
		if err != nil {
			return body, false
		}
		if _, err := io.Copy(pw, part); err != nil {
			return body, false
		}
	}
	if mw.Close() != nil {
		return body, false
	}
	return buf.Bytes(), true
}
