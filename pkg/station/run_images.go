package station

import (
	"fmt"

	"github.com/isannai/mesh/pkg/engine/manifest"
)

// mergeImagesAlias folds a run's "images" into its "image": the job API takes
// several pictures as "image": [...] (the name OpenAI and sd.cpp use) and also
// as "images": [...]. Pictures keep their order, "image" first, then "images";
// one picture stays a plain string. Nothing happens when the run has no
// "images", or the manifest has a param of that name, or no "image" param.
// A value that is neither a string nor an array is refused here; what is
// inside the array is checked where the engine body is encoded.
func mergeImagesAlias(run map[string]any, rs *manifest.RunSpec) error {
	if _, ok := run["images"]; !ok {
		return nil
	}
	hasImage := false
	for _, p := range rs.Params {
		switch p.Name {
		case "images":
			return nil // the manifest's own param
		case "image":
			hasImage = true
		}
	}
	if !hasImage {
		return nil
	}
	var all []any
	for _, k := range []string{"image", "images"} {
		switch v := run[k].(type) {
		case nil:
		case string:
			all = append(all, v)
		case []any:
			all = append(all, v...)
		default:
			return fmt.Errorf("run.%s: want a base64 picture or an array of them, got %T", k, v)
		}
	}
	delete(run, "images")
	switch len(all) {
	case 0:
		delete(run, "image")
	case 1:
		run["image"] = all[0]
	default:
		run["image"] = all
	}
	return nil
}
