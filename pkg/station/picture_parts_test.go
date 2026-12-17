package station

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/isannai/mesh/pkg/setup"
	"github.com/isannai/mesh/pkg/tunnel"
)

// editFormBody builds a multipart edit body: a prompt, then the file parts given
// as name=content, in order.
func editFormBody(t *testing.T, files ...string) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "put the person in the room")
	for _, f := range files {
		name, content, _ := strings.Cut(f, "=")
		fw, err := mw.CreateFormFile(name, "x.png")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte(content))
	}
	_ = mw.Close()
	return mw.FormDataContentType(), buf.Bytes()
}

// fileParts lists a multipart body's file parts as name=content, in order,
// and its text fields as name:value.
func fileParts(t *testing.T, ct string, body []byte) string {
	t.Helper()
	var out []string
	for _, p := range readParts(t, ct, body) {
		if p.file != "" {
			out = append(out, p.name+"="+p.data)
		} else {
			out = append(out, p.name+":"+p.data)
		}
	}
	return strings.Join(out, ",")
}

// TestNormalizePictureParts: images / images[] and image mixed with image[]
// become image[] in the order sent; a body sd.cpp already reads is untouched.
func TestNormalizePictureParts(t *testing.T) {
	cases := []struct {
		files   []string
		changed bool
		want    string
	}{
		{[]string{"image=A"}, false, "prompt:put the person in the room,image=A"},
		{[]string{"image[]=A", "image[]=B", "mask=M"}, false, "prompt:put the person in the room,image[]=A,image[]=B,mask=M"},
		{[]string{"images[]=A", "images[]=B", "mask=M"}, true, "prompt:put the person in the room,image[]=A,image[]=B,mask=M"},
		{[]string{"images=A"}, true, "prompt:put the person in the room,image[]=A"},
		{[]string{"image=A", "mask=M", "image[]=B"}, true, "prompt:put the person in the room,image[]=A,mask=M,image[]=B"},
	}
	for _, c := range cases {
		ct, body := editFormBody(t, c.files...)
		out, changed := normalizePictureParts(ct, body)
		if changed != c.changed {
			t.Errorf("%v: changed=%v, want %v", c.files, changed, c.changed)
		}
		if got := fileParts(t, ct, out); got != c.want {
			t.Errorf("%v: %s, want %s", c.files, got, c.want)
		}
	}
	if out, changed := normalizePictureParts("application/json", []byte(`{"image":"x"}`)); changed || string(out) != `{"image":"x"}` {
		t.Error("a JSON body was changed")
	}
}

// TestServiceProxyPictureParts: a free node's direct edit call reaches the
// engine with every picture as image[], and more than maxInputPictures is
// refused before the engine.
func TestServiceProxyPictureParts(t *testing.T) {
	eng, engine := newMPEngine(b64("RESULT"))
	defer engine.Close()
	p := &Provider{Base: &tunnel.Base{}}
	p.Cfg.Services = []setup.ServiceEntry{{Name: "sd-api", Addr: strings.TrimPrefix(engine.URL, "http://")}}
	p.pictureRuleFor = func(string) (string, bool) { return "flux", true }
	srv := httptest.NewServer(http.HandlerFunc(p.HandleServiceProxy))
	defer srv.Close()

	post := func(files ...string) int {
		ct, body := editFormBody(t, files...)
		resp, err := http.Post(srv.URL+"/svc/sd-api/v1/images/edits", ct, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("images[]=BG", "images[]=PERSON", "mask=M"); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	ct, body, _ := eng.get()
	if got := fileParts(t, ct, body); got != "prompt:put the person in the room,image[]=BG,image[]=PERSON,mask=M" {
		t.Errorf("engine got %s", got)
	}

	many := make([]string, maxInputPictures+1)
	for i := range many {
		many[i] = "image[]=P"
	}
	eng2, engine2 := newMPEngine(b64("RESULT"))
	defer engine2.Close()
	p.Cfg.Services[0].Addr = strings.TrimPrefix(engine2.URL, "http://")
	if code := post(many...); code != http.StatusBadRequest {
		t.Errorf("%d pictures = %d, want 400", len(many), code)
	}
	if _, _, seen := eng2.get(); seen {
		t.Error("the engine was called for too many pictures")
	}
}
