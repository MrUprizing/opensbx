package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestImageReferenceNormalizationAndArchitectureSelection(t *testing.T) {
	ref, err := imageRef("docker.io/library/node")
	if err != nil || ref != "docker.io/library/node:latest" {
		t.Fatalf("normalized image = %q, %v", ref, err)
	}
	for _, bad := range []string{"", "-option", "node\nlatest", "node\x00tag", "registry::malformed"} {
		if _, err := imageRef(bad); err == nil {
			t.Errorf("invalid image reference %q accepted", bad)
		}
	}
	var im imageInfo
	_ = json.Unmarshal([]byte(`{"Variants":[{"Platform":{"Architecture":"amd64","OS":"linux"}},{"Platform":{"Architecture":"arm64","OS":"linux"}}]}`), &im)
	v, err := nativeVariant(im)
	if err != nil || v.Platform.Architecture != "arm64" {
		t.Fatalf("native variant = %+v, %v", v, err)
	}
}

func TestNativeImageInventoryPropagatesCLIFailure(t *testing.T) {
	runner := &scriptedRunner{t: t}
	runner.run = func([]string, io.Reader, io.Writer, io.Writer) error {
		return errors.New("image inventory unavailable")
	}
	client, _ := testClient(t, runner)
	if _, err := client.images(context.Background()); err == nil || !strings.Contains(err.Error(), "CLI execution failed") || strings.Contains(err.Error(), "inventory unavailable") {
		t.Fatalf("image inventory error leaked native diagnostics or lost failure status: %v", err)
	}
}

func TestNativeImageInventoryRejectsMalformedIncompleteAndAmbiguousRows(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		ref           string
		want          string
	}{
		{name: "invalid JSON", payload: `not-json`, ref: "node:latest", want: "invalid Apple image list JSON"},
		{name: "unknown inventory is not a cache miss", payload: `null`, ref: "node:latest", want: "invalid Apple image list JSON"},
		{name: "incomplete record", payload: `[{}]`, ref: "node:latest", want: "incomplete Apple image JSON"},
		{name: "ambiguous digest alias", payload: `[{"ID":"sha256:same","Configuration":{"Name":"node:one","Descriptor":{"Digest":"sha256:same"}}},{"ID":"sha256:same","Configuration":{"Name":"node:two","Descriptor":{"Digest":"sha256:same"}}}]`, ref: "sha256:same", want: "multiple references"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &scriptedRunner{t: t}
			runner.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
				if !reflect.DeepEqual(args, []string{"image", "list", "--format", "json"}) {
					t.Fatalf("unexpected inventory command %v", args)
				}
				_, _ = io.WriteString(out, tc.payload)
				return nil
			}
			client, _ := testClient(t, runner)
			if _, err := client.findImage(context.Background(), tc.ref); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("findImage error=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestNativeVariantRejectsPlatformsOutsideLinuxArm64(t *testing.T) {
	var image imageInfo
	_ = json.Unmarshal([]byte(`{"Variants":[{"Platform":{"Architecture":"amd64","OS":"linux"}},{"Platform":{"Architecture":"arm64","OS":"darwin"}}]}`), &image)
	if _, err := nativeVariant(image); err == nil || !strings.Contains(err.Error(), "no locally available linux/arm64 variant") {
		t.Fatalf("nativeVariant wrong-platform error=%v", err)
	}
}
