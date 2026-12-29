package oci

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"testing"
)

func TestParseRef(t *testing.T) {
	for in, want := range map[string]Ref{
		"alpine":                       {"registry-1.docker.io", "library/alpine", "latest"},
		"alpine:3.24.2":                {"registry-1.docker.io", "library/alpine", "3.24.2"},
		"user/app:v1":                  {"registry-1.docker.io", "user/app", "v1"},
		"docker.io/library/alpine":     {"registry-1.docker.io", "library/alpine", "latest"},
		"ghcr.io/o/r:tag":              {"ghcr.io", "o/r", "tag"},
		"localhost:5000/app":           {"localhost:5000", "app", "latest"},
		"ghcr.io/o/r@sha256:abc":       {"ghcr.io", "o/r", "sha256:abc"},
		"registry.example.com:443/a/b": {"registry.example.com:443", "a/b", "latest"},
	} {
		got, err := ParseRef(in)
		if err != nil || got != want {
			t.Errorf("%s: got %+v, %v; want %+v", in, got, err, want)
		}
	}
}

func layer(entries ...File) Layer { return FilesLayer(entries) }

func TestFlattenAppliesWhiteoutsAndOpaqueDirs(t *testing.T) {
	base := layer(
		File{Name: "etc", Dir: true, Mode: 0o755},
		File{Name: "etc/keep", Data: []byte("kept"), Mode: 0o644},
		File{Name: "etc/gone", Data: []byte("x"), Mode: 0o644},
		File{Name: "opt/old/a", Data: []byte("a"), Mode: 0o644},
		File{Name: "opt/old/b", Data: []byte("b"), Mode: 0o644},
		File{Name: "bin/sh", Linkname: "busybox"},
	)
	top := layer(
		File{Name: "etc/.wh.gone"},
		File{Name: "opt/old/.wh..wh..opq"},
		File{Name: "opt/old/new", Data: []byte("new"), Mode: 0o644},
		File{Name: "etc/keep", Data: []byte("replaced"), Mode: 0o600},
	)
	var out bytes.Buffer
	if err := Flatten([]Layer{base, top}, nil, t.TempDir(), &out); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	tr := tar.NewReader(&out)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		got[h.Name] = string(data) + h.Linkname
	}
	want := map[string]string{
		"etc/": "", "etc/keep": "replaced", "opt/": "", "opt/old/": "", "opt/old/new": "new",
		"bin/": "", "bin/sh": "busybox",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

// SNOWGLOBE_LIVE_PULL=alpine:3.24.2 pulls and flattens a real image and writes it to $SNOWGLOBE_LIVE_OUT.
func TestPullLive(t *testing.T) {
	ref := os.Getenv("SNOWGLOBE_LIVE_PULL")
	if ref == "" {
		t.Skip("set SNOWGLOBE_LIVE_PULL to pull a real image")
	}
	img, err := Pull(ref)
	if err != nil {
		t.Fatal(err)
	}
	if img.Config.Architecture != "arm64" {
		t.Fatalf("architecture %s", img.Config.Architecture)
	}
	out, err := os.Create(os.Getenv("SNOWGLOBE_LIVE_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	if err := Flatten(img.Layers, nil, t.TempDir(), out); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d layers, cmd %v", ref, len(img.Layers), img.Config.Config.Cmd)
}

func TestAHardLinkKeepsItsContentsWhenALaterLayerTakesItsTarget(t *testing.T) {
	link := func(name, target string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target, Mode: 0o755}
	}
	layer := func(files ...any) Layer {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, f := range files {
			h, _ := f.(*tar.Header)
			data := ""
			if h == nil {
				kv, _ := f.([2]string)
				h, data = &tar.Header{Name: kv[0], Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(kv[1]))}, kv[1]
			}
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			_, _ = tw.Write([]byte(data))
		}
		_ = tw.Close()
		return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b.Bytes())), nil }
	}
	var out bytes.Buffer
	err := Flatten([]Layer{
		layer([2]string{"gone", "1"}, link("a", "gone"), link("b", "a"), [2]string{"over", "2"}, link("c", "over"), [2]string{"kept", "3"}, link("d", "kept")),
		layer([2]string{".wh.gone", ""}, [2]string{"over", "new"}),
	}, nil, t.TempDir(), &out)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for tr := tar.NewReader(&out); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		data, _ := io.ReadAll(tr)
		got[h.Name] = string(data)
		if h.Typeflag == tar.TypeLink {
			got[h.Name] = "-> " + h.Linkname
		}
	}
	want := map[string]string{"a": "1", "b": "1", "over": "new", "c": "2", "kept": "3", "d": "-> kept"}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFlattenPutsFilesOverTheLayersKnowingTheirs(t *testing.T) {
	base := layer(File{Name: "lib", Dir: true, Mode: 0o755}, File{Name: "lib/a", Data: []byte("old")}, File{Name: "gone", Data: []byte("x")})
	second := layer(File{Name: ".wh.gone"})
	var out bytes.Buffer
	err := Flatten([]Layer{base, second}, func(under Tree) ([]File, error) {
		if !under.Has("lib/a") || under.Has("gone") || under.Has("usr") {
			t.Errorf("lib/a %v, gone %v, usr %v", under.Has("lib/a"), under.Has("gone"), under.Has("usr"))
		}
		return []File{{Name: "lib/a", Data: []byte("new")}, {Name: "usr/b", Data: []byte("b")}}, nil
	}, t.TempDir(), &out)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for tr := tar.NewReader(&out); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		data, _ := io.ReadAll(tr)
		got[h.Name] = string(data)
	}
	if want := map[string]string{"lib/": "", "lib/a": "new", "usr/": "", "usr/b": "b"}; !maps.Equal(got, want) {
		t.Errorf("got %v", got)
	}

	failing := func(Tree) ([]File, error) { return nil, io.ErrUnexpectedEOF }
	if err := Flatten([]Layer{base}, failing, t.TempDir(), io.Discard); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("got %v", err)
	}
}

// A top layer can read what is under it, through the links images make of their directories.
func TestTheTopLayerReadsWhatIsUnderIt(t *testing.T) {
	base := FilesLayer([]File{
		{Name: "etc/pki/bundle.pem", Mode: 0o644, Data: []byte("old")},
		{Name: "etc/pki/link.crt", Linkname: "bundle.pem"},
		{Name: "etc/ssl/certs", Linkname: "../pki"},
		{Name: "abs", Linkname: "/etc/ssl/certs/link.crt"},
		{Name: "loop", Linkname: "loop"},
	})
	newer := FilesLayer([]File{{Name: "etc/pki/bundle.pem", Mode: 0o644, Data: []byte("new")}})
	err := Flatten([]Layer{base, newer}, func(under Tree) ([]File, error) {
		for _, name := range []string{"etc/pki/bundle.pem", "etc/ssl/certs/link.crt", "/abs"} {
			if at, data, err := under.Read(name); err != nil || at != "etc/pki/bundle.pem" || string(data) != "new" {
				t.Errorf("%s: %s %q %v", name, at, data, err)
			}
		}
		if at, data, err := under.Read("etc/ssl/certs/none"); err != nil || at != "etc/pki/none" || data != nil {
			t.Errorf("a missing file: %s %q %v", at, data, err)
		}
		if _, _, err := under.Read("loop"); err == nil {
			t.Error("a link to itself was read")
		}
		return nil, nil
	}, t.TempDir(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
}
