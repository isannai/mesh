package station

// multi_image_encode_test.go — several pictures in one picture-edit request
// (ST-02): an "image" array goes to the engine as repeated "image[]" file parts
// in the array's order, next to the mask, and a file field holding something
// that is not a base64 file is refused instead of silently dropped.

import (
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

type mpPart struct {
	name, file, data string
}

// readParts lists the parts of a multipart body in the order they were written.
func readParts(t *testing.T, ctype string, body []byte) []mpPart {
	t.Helper()
	mt, params, err := mime.ParseMediaType(ctype)
	if err != nil || mt != "multipart/form-data" {
		t.Fatalf("Content-Type = %q, want multipart/form-data", ctype)
	}
	var out []mpPart
	mr := multipart.NewReader(strings.NewReader(string(body)), params["boundary"])
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		data, _ := io.ReadAll(p)
		out = append(out, mpPart{p.FormName(), p.FileName(), string(data)})
	}
	return out
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// TestEncodeMultipart_ImageArray: the array's order is kept, as image[] parts,
// and the mask goes in the same body as one "mask" part.
func TestEncodeMultipart_ImageArray(t *testing.T) {
	body := `{"prompt":"put the person in the room","image":["` + b64("BACKGROUND") + `","` + b64("PERSON") + `","` + b64("THIRD") + `"],"mask":"` + b64("MASK") + `"}`
	enc, ctype, err := encodeMultipart([]byte(body), []string{"image", "mask"})
	if err != nil {
		t.Fatal(err)
	}
	var images []string
	var mask []string
	for _, p := range readParts(t, ctype, enc) {
		switch p.name {
		case "image[]":
			if p.file == "" {
				t.Errorf("image[] part without a file name")
			}
			images = append(images, p.data)
		case "image":
			t.Errorf("an array must not also produce a plain image part")
		case "mask":
			mask = append(mask, p.data)
		}
	}
	if strings.Join(images, ",") != "BACKGROUND,PERSON,THIRD" {
		t.Errorf("image[] parts = %v, want BACKGROUND,PERSON,THIRD in that order", images)
	}
	if len(mask) != 1 || mask[0] != "MASK" {
		t.Errorf("mask parts = %v, want one MASK", mask)
	}
}

// TestEncodeMultipart_SingleImage: one picture as a string stays one "image" part.
func TestEncodeMultipart_SingleImage(t *testing.T) {
	enc, ctype, err := encodeMultipart([]byte(`{"prompt":"x","image":"`+b64("ONE")+`"}`), []string{"image", "mask"})
	if err != nil {
		t.Fatal(err)
	}
	parts := readParts(t, ctype, enc)
	var got []string
	for _, p := range parts {
		if p.file != "" {
			got = append(got, p.name+"="+p.data)
		}
	}
	if strings.Join(got, ",") != "image=ONE" {
		t.Errorf("file parts = %v, want image=ONE", got)
	}
}

// TestEncodeMultipart_FileFieldValues: what a file field may hold.
func TestEncodeMultipart_FileFieldValues(t *testing.T) {
	cases := []struct {
		name, image string
		ok          bool
		files       int
	}{
		{"absent", `null`, true, 0},
		{"empty string", `""`, true, 0},
		{"empty array", `[]`, true, 0},
		{"one in an array", `["` + b64("A") + `"]`, true, 1},
		{"number", `5`, false, 0},
		{"object", `{"a":1}`, false, 0},
		{"array with a number", `["` + b64("A") + `",5]`, false, 0},
		{"array with an empty string", `["` + b64("A") + `",""]`, false, 0},
		{"array with bad base64", `["` + b64("A") + `","%%%"]`, false, 0},
	}
	for _, c := range cases {
		enc, ctype, err := encodeMultipart([]byte(`{"prompt":"x","image":`+c.image+`}`), []string{"image", "mask"})
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.name, err, c.ok)
			continue
		}
		if err != nil {
			continue
		}
		n := 0
		for _, p := range readParts(t, ctype, enc) {
			if p.file != "" {
				n++
			}
		}
		if n != c.files {
			t.Errorf("%s: %d file parts, want %d", c.name, n, c.files)
		}
	}
}

// TestImg2ImgMultipart_ImageArrayEndToEnd: a job submit with two pictures and a
// mask reaches the engine as image[] ×2 (in order) + mask in one multipart.
func TestImg2ImgMultipart_ImageArrayEndToEnd(t *testing.T) {
	eng, engine := newMPEngine(b64("RESULT"))
	defer engine.Close()
	srv := newAPIHandler(t, engine, sdEditAPI())

	reqBody := `{"service":"sd-api","path":"/v1/images/edits","run":{"prompt":"run","image":["` + b64("BG") + `","` + b64("PERSON") + `"],"mask":"` + b64("MASK") + `","strength":0.8},"wait":true}`
	resp, err := http.Post(srv.URL+"/svc/sd-api/v1/jobs", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d body=%s", resp.StatusCode, b)
	}
	ct, body, seen := eng.get()
	if !seen {
		t.Fatal("engine never received the request")
	}
	var order []string
	for _, p := range readParts(t, ct, body) {
		if p.file != "" {
			order = append(order, p.name+"="+p.data)
		}
	}
	if strings.Join(order, ",") != "image[]=BG,image[]=PERSON,mask=MASK" {
		t.Errorf("engine file parts = %v", order)
	}
}

// TestImg2ImgMultipart_BadImageRefused: a file field the station cannot encode
// is refused at submit (400), not sent to the engine without a picture.
func TestImg2ImgMultipart_BadImageRefused(t *testing.T) {
	eng, engine := newMPEngine(b64("RESULT"))
	defer engine.Close()
	srv := newAPIHandler(t, engine, sdEditAPI())

	reqBody := `{"service":"sd-api","path":"/v1/images/edits","run":{"prompt":"run","image":["` + b64("BG") + `",7]},"wait":true}`
	resp, err := http.Post(srv.URL+"/svc/sd-api/v1/jobs", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d body=%s, want 400", resp.StatusCode, b)
	}
	if _, _, seen := eng.get(); seen {
		t.Error("the engine must not be called")
	}
}

// TestImg2ImgMultipart_ImagesAlias: the job API also takes the pictures as
// "images" - alone, or after "image" - and they reach the engine in order.
func TestImg2ImgMultipart_ImagesAlias(t *testing.T) {
	cases := []struct{ run, want string }{
		{`"images":["` + b64("BG") + `","` + b64("PERSON") + `"]`, "image[]=BG,image[]=PERSON,mask=MASK"},
		{`"images":"` + b64("BG") + `"`, "image=BG,mask=MASK"},
		{`"image":"` + b64("BG") + `","images":["` + b64("PERSON") + `","` + b64("HAT") + `"]`, "image[]=BG,image[]=PERSON,image[]=HAT,mask=MASK"},
	}
	for _, c := range cases {
		eng, engine := newMPEngine(b64("RESULT"))
		srv := newAPIHandler(t, engine, sdEditAPI())
		reqBody := `{"service":"sd-api","path":"/v1/images/edits","run":{"prompt":"run",` + c.run + `,"mask":"` + b64("MASK") + `"},"wait":true}`
		resp, err := http.Post(srv.URL+"/svc/sd-api/v1/jobs", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status=%d body=%s", c.run[:12], resp.StatusCode, b)
			engine.Close()
			continue
		}
		ct, body, _ := eng.get()
		var order []string
		for _, p := range readParts(t, ct, body) {
			if p.file != "" {
				order = append(order, p.name+"="+p.data)
			}
		}
		if strings.Join(order, ",") != c.want {
			t.Errorf("%s: engine file parts = %v, want %s", c.run[:12], order, c.want)
		}
		engine.Close()
	}

	// not a picture: refused before the engine
	eng, engine := newMPEngine(b64("RESULT"))
	defer engine.Close()
	srv := newAPIHandler(t, engine, sdEditAPI())
	resp, err := http.Post(srv.URL+"/svc/sd-api/v1/jobs", "application/json",
		strings.NewReader(`{"service":"sd-api","path":"/v1/images/edits","run":{"prompt":"run","images":7},"wait":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("images:7 status=%d, want 400", resp.StatusCode)
	}
	if _, _, seen := eng.get(); seen {
		t.Error("the engine must not be called for images:7")
	}
}
