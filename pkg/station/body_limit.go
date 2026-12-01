package station

// body_limit.go - how much of a request body the station reads.
//
// The job door (/svc/<service>/v1/jobs) and the picture check read the whole body
// before they look at it. Nothing capped that: a 64 MB body that is not even JSON
// was answered 400, but the station had already spent about 250 MB holding and
// parsing it (2026-10-27 dev QA M-1, STN-11). A free node's door lets anyone
// send one, so a few of them at once could take the station's memory.
//
// The cap is isannd's bodyLimitLarge (GLink cmd/isannd/body_limit.go), the size an
// image-to-image job needs: its picture travels in the body as base64, about 16 MB
// at 4K and twice that with a mask. isannd refuses a bigger body at its door too;
// this is the same check for a direct call or a local tool that does not pass it.
//
// It is checked twice, as in isannd. A body that says how long it is
// (Content-Length) is refused before a byte is read; one that does not, or that
// lies, fails the read once the cap is passed (http.MaxBytesReader).

import (
	"errors"
	"fmt"
	"io"
	"net/http"
)

const maxRequestBody int64 = 32 << 20

var errBodyTooLarge = errors.New("request body too large")

// bodyTooLargeMessage is the 413 text, worded as isannd's writeBodyTooLarge.
var bodyTooLargeMessage = fmt.Sprintf("request body is over the limit of this endpoint (%d MiB)", maxRequestBody>>20)

// readRequestBody reads r's body, up to maxRequestBody bytes. A body over the cap
// returns an error that isBodyTooLarge reports; the caller answers it with 413.
func readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.ContentLength > maxRequestBody {
		return nil, errBodyTooLarge
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
}

// isBodyTooLarge reports an error from readRequestBody caused by the cap.
func isBodyTooLarge(err error) bool {
	if errors.Is(err, errBodyTooLarge) {
		return true
	}
	var tooBig *http.MaxBytesError
	return errors.As(err, &tooBig)
}
