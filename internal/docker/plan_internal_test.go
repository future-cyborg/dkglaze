package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	imageapi "github.com/moby/moby/api/types/image"

	"github.com/future-cyborg/dkglaze/internal/config"
)

func assertPlan(t *testing.T, got, want *buildPlan) {
	t.Helper()

	if got.Image != want.Image || got.FinalTag != want.FinalTag {
		t.Fatalf("image/final: got (%q, %q), want (%q, %q)", got.Image, got.FinalTag, want.Image, want.FinalTag)
	}

	if len(got.Steps) != len(want.Steps) {
		t.Fatalf("got %d steps, want %d: %+v", len(got.Steps), len(want.Steps), got.Steps)
	}

	for i := range want.Steps {
		g, w := got.Steps[i], want.Steps[i]
		if g.Template != w.Template || g.FromTag != w.FromTag || g.ResultTag != w.ResultTag ||
			!slices.Equal(g.Args, w.Args) {
			t.Errorf("step %d:\n got:  %+v\n want: %+v", i, g, w)
		}
	}
}

func TestPlanBuild(t *testing.T) {
	cases := []struct {
		name     string
		image    string
		resolved *config.ResolvedConfig
		userArgs []string
		want     *buildPlan
	}{
		{
			name:  "two templates chain from base image through intermediate tags",
			image: "ubuntu:22.04",
			resolved: &config.ResolvedConfig{
				Suffix: "dev",
				Build: config.Build{
					Templates: []string{"a", "b"},
					Args:      []config.BuildArg{{Key: "FOO", Value: "bar"}},
				},
			},
			userArgs: []string{"--no-cache"},
			want: &buildPlan{
				Image:    "ubuntu:22.04",
				FinalTag: "ubuntu-dev:22.04",
				Steps: []buildStep{
					{
						Template: "a", FromTag: "ubuntu:22.04", ResultTag: "ubuntu-dev.0:22.04",
						Args: []string{"--build-arg", "FOO=bar", "--no-cache"},
					},
					{
						Template: "b", FromTag: "ubuntu-dev.0:22.04", ResultTag: "ubuntu-dev.1:22.04",
						Args: []string{"--build-arg", "FOO=bar", "--no-cache"},
					},
				},
			},
		},
		{
			name:     "digest reference drops the digest and defaults to latest",
			image:    "ubuntu@sha256:abc123",
			resolved: &config.ResolvedConfig{Suffix: "dev", Build: config.Build{Templates: []string{"a"}}},
			want: &buildPlan{
				Image:    "ubuntu@sha256:abc123",
				FinalTag: "ubuntu-dev:latest",
				Steps: []buildStep{
					{Template: "a", FromTag: "ubuntu@sha256:abc123", ResultTag: "ubuntu-dev.0:latest"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planBuild(tc.image, tc.resolved, tc.userArgs)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			assertPlan(t, got, tc.want)
		})
	}
}

func TestPlanBuild_NoTemplatesIsError(t *testing.T) {
	_, err := planBuild("ubuntu", &config.ResolvedConfig{Suffix: "dev"}, nil)
	if !errors.Is(err, errNoTemplates) {
		t.Fatalf("want errNoTemplates, got %v", err)
	}
}

func TestBuildStepCommand_DisplayStrings(t *testing.T) {
	cases := []struct {
		name string
		step buildStep
		want string
	}{
		{
			name: "with build args and user args",
			step: buildStep{
				Template: "a", ResultTag: "ubuntu-dev.0:22.04",
				Args: []string{"--build-arg", "FOO=bar", "--no-cache"},
			},
			want: "docker build --label com.dkglaze=true -t ubuntu-dev.0:22.04 -f <a.dockerfile> " +
				"--build-arg FOO=bar --no-cache <context>",
		},
		{
			name: "no extra args",
			step: buildStep{Template: "base", ResultTag: "img-x.0:latest"},
			want: "docker build --label com.dkglaze=true -t img-x.0:latest -f <base.dockerfile> <context>",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(tc.step.displayCommand(), " "); got != tc.want {
				t.Errorf("display:\n got:  %q\n want: %q", got, tc.want)
			}
		})
	}
}

func TestBuildStepCommand_ExecutionUsesRealPaths(t *testing.T) {
	step := buildStep{
		Template: "a", ResultTag: "ubuntu-dev.0:22.04",
		Args: []string{"--build-arg", "FOO=bar"},
	}

	got := strings.Join(step.command("/tmp/a.dockerfile", "/cfg/templates"), " ")
	want := "docker build --label com.dkglaze=true -t ubuntu-dev.0:22.04 -f /tmp/a.dockerfile " +
		"--build-arg FOO=bar /cfg/templates"

	if got != want {
		t.Errorf("execution:\n got:  %q\n want: %q", got, want)
	}

	// The step's own Args must not be mutated by building the argv.
	if !slices.Equal(step.Args, []string{"--build-arg", "FOO=bar"}) {
		t.Errorf("step.Args mutated: %q", step.Args)
	}
}

func TestSelectProfile(t *testing.T) {
	conf := &config.Config{Defaults: config.Defaults{Profile: "default"}}

	cases := []struct {
		name      string
		requested string
		want      profileSelection
	}{
		{name: "defaults when not requested", requested: "", want: profileSelection{Active: "default"}},
		{
			name: "requested overrides default", requested: "other",
			want: profileSelection{Requested: "other", Active: "other"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectProfile(conf, tc.requested)
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}

			if got.explicit() != (tc.requested != "") {
				t.Errorf("explicit() = %t, want %t", got.explicit(), tc.requested != "")
			}
		})
	}
}

func TestPlanRun(t *testing.T) {
	resolved := &config.ResolvedConfig{
		Suffix: "dev",
		Run:    config.Run{Args: []string{"--rm"}, Mounts: []string{"/a:/a"}},
	}

	got := planRun("ubuntu:22.04", resolved, "myname", []string{"-it"})

	if got.Image != "ubuntu-dev:22.04" {
		t.Errorf("image: got %q, want %q", got.Image, "ubuntu-dev:22.04")
	}

	want := []string{
		"docker", "run", "--name", "myname", "--rm", "--volume", "/a:/a", "-it", "ubuntu-dev:22.04",
	}
	if !slices.Equal(got.Command, want) {
		t.Errorf("command:\n got:  %q\n want: %q", got.Command, want)
	}
}

func TestPlanRun_NoNameOmitsFlag(t *testing.T) {
	resolved := &config.ResolvedConfig{
		Suffix: "dev",
		Run:    config.Run{Args: []string{"--rm"}, Mounts: []string{"/a:/a"}},
	}

	got := planRun("ubuntu:22.04", resolved, "", []string{"-it"})

	want := []string{"docker", "run", "--rm", "--volume", "/a:/a", "-it", "ubuntu-dev:22.04"}
	if !slices.Equal(got.Command, want) {
		t.Errorf("command:\n got:  %q\n want: %q", got.Command, want)
	}
}

func TestSanitizeNamePart(t *testing.T) {
	cases := []struct{ in, want string }{
		{in: "MyProject", want: "myproject"},
		{in: "my project!", want: "my-project"},
		{in: "a  --  b", want: "a-b"},
		{in: "keep_under.score", want: "keep_under.score"},
		{in: "--edge--", want: "edge"},
		{in: ".hidden", want: "hidden"},
		{in: "!!!", want: ""},
		{in: "", want: ""},
	}

	for _, tc := range cases {
		if got := sanitizeNamePart(tc.in); got != tc.want {
			t.Errorf("sanitizeNamePart(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestContainerName(t *testing.T) {
	cases := []struct {
		name, dir, profile, id, want string
	}{
		{name: "all parts", dir: "/home/u/myproject", profile: "default", id: "a1b2", want: "myproject-default-a1b2"},
		{name: "sanitizes dir", dir: "/x/My Project", profile: "gpu", id: "ff00", want: "my-project-gpu-ff00"},
		{name: "empty dir base skipped", dir: "/", profile: "default", id: "a1b2", want: "default-a1b2"},
		{name: "empty profile skipped", dir: "/x/proj", profile: "!!", id: "a1b2", want: "proj-a1b2"},
		{name: "empty id skipped", dir: "/x/proj", profile: "dev", id: "", want: "proj-dev"},
		{name: "all empty", dir: "/", profile: "", id: "", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := containerName(tc.dir, tc.profile, tc.id); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHasNameFlag(t *testing.T) {
	cases := []struct {
		name string
		args [][]string
		want bool
	}{
		{name: "none", args: [][]string{{"--rm"}, {"-it"}}, want: false},
		{name: "separate", args: [][]string{{"--rm"}, {"--name", "x"}}, want: true},
		{name: "equals", args: [][]string{{"--name=x"}}, want: true},
		{name: "in second list", args: [][]string{nil, {"--name=x"}}, want: true},
		{name: "no lists", want: false},
		{name: "prefix only is not a flag", args: [][]string{{"--names"}}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasNameFlag(tc.args...); got != tc.want {
				t.Errorf("got %t, want %t", got, tc.want)
			}
		})
	}
}

func TestNameFlag(t *testing.T) {
	if got := nameFlag(""); got != nil {
		t.Errorf("nameFlag(\"\") = %q, want nil", got)
	}

	if got := nameFlag("n"); !slices.Equal(got, []string{"--name", "n"}) {
		t.Errorf("nameFlag(\"n\") = %q", got)
	}
}

func TestApplyRunFeatures_CollectsArgsAndWarnings(t *testing.T) {
	conf := &config.Config{
		Features: map[string]config.Feature{
			"withbuild": {
				Build: config.Build{Templates: []string{"a"}},
				Run:   config.Run{Args: []string{"-x"}, Mounts: []string{"/m:/m"}},
			},
		},
	}
	prov := &config.LocalProvenance{Features: map[string]bool{"withbuild": true}}

	args, mounts, warnings, err := applyRunFeatures(context.Background(), conf, prov, &RunOptions{
		Features: []string{"withbuild"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !slices.Equal(args, []string{"-x"}) {
		t.Errorf("args: got %q, want [-x]", args)
	}

	wantMounts := []config.MountEntry{{Feature: "withbuild", Mount: "/m:/m", Priority: config.DefaultMountPriority}}
	if !slices.Equal(mounts, wantMounts) {
		t.Errorf("mounts: got %+v, want %+v", mounts, wantMounts)
	}

	if len(warnings) != 2 ||
		!strings.Contains(warnings[0], "has build config") ||
		!strings.Contains(warnings[1], `"withbuild" from local config`) {
		t.Errorf("warnings: got %q", warnings)
	}
}

func TestApplyRunFeatures_UnknownFeatureIsError(t *testing.T) {
	conf := &config.Config{}

	_, _, _, err := applyRunFeatures(context.Background(), conf, &config.LocalProvenance{}, &RunOptions{
		Features: []string{"missing"},
	})
	if err == nil {
		t.Fatal("expected error for unknown feature, got nil")
	}
}

func TestImageLabel(t *testing.T) {
	cases := []struct {
		name string
		img  imageapi.Summary
		want string
	}{
		{name: "first tag wins", img: imageapi.Summary{ID: "sha256:a", RepoTags: []string{"x:1", "x:2"}}, want: "x:1"},
		{name: "untagged falls back to ID", img: imageapi.Summary{ID: "sha256:b"}, want: "sha256:b"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := imageLabel(&tc.img); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestListLines(t *testing.T) {
	items := []imageapi.Summary{
		{ID: "sha256:a", RepoTags: []string{"x:1", "x:2"}},
		{ID: "sha256:b"},
	}

	want := []string{"x:1", "x:2", "sha256:b"}
	if got := listLines(items); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNonDkglazeTags(t *testing.T) {
	items := []imageapi.Summary{
		{ID: "1", RepoTags: []string{"ubuntu:22.04", danglingImageTag}},
		{ID: "2", RepoTags: []string{"mine:1"}, Labels: map[string]string{dkglazeLabel: "true"}},
		{ID: "3", RepoTags: []string{"alpine:3"}},
	}

	want := []string{"ubuntu:22.04", "alpine:3"}
	if got := nonDkglazeTags(items); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
