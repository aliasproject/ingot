package project

import "testing"

func TestValidateMount(t *testing.T) {
	for setting, ok := range map[string]bool{
		"none": true, "workdir": true, "/src": true, "/app": true, "/srv/app/": true,
		"": false, "src": false, "/": false, "/..": false, "/a:b": false, "/a,b": false, "app": false,
	} {
		if err := ValidateMount(setting); (err == nil) != ok {
			t.Errorf("ValidateMount(%q) = %v, want ok=%v", setting, err, ok)
		}
	}
}

func TestMountTarget(t *testing.T) {
	cases := []struct{ setting, workdir, want string }{
		{MountNone, "/app", ""},
		{MountWorkdir, "/usr/src/app", "/usr/src/app"},
		{MountWorkdir, "/srv/app/", "/srv/app"},
		{MountWorkdir, "", DefaultMountPath},  // image sets no WORKDIR
		{MountWorkdir, "/", DefaultMountPath}, // never over the whole filesystem
		{"/src", "/app", "/src"},
		{DefaultMountPath, "/whatever", DefaultMountPath},
	}
	for _, c := range cases {
		if got := mountTarget(c.setting, c.workdir); got != c.want {
			t.Errorf("mountTarget(%q, %q) = %q, want %q", c.setting, c.workdir, got, c.want)
		}
	}
}

func TestMountSettingOnlyForProjectsThatChooseIt(t *testing.T) {
	app := &Project{Runtime: RuntimeApp, Mount: MountNone}
	if app.MountSetting() != MountNone || mountLabelValue(app) != MountNone {
		t.Errorf("app: setting %q, label %q, want none", app.MountSetting(), mountLabelValue(app))
	}
	// An app created before this setting existed keeps /app.
	if got := (&Project{Runtime: RuntimeApp}).MountSetting(); got != DefaultMountPath {
		t.Errorf("app without a label: %q, want %s", got, DefaultMountPath)
	}
	for _, rt := range []string{"", RuntimePHP, RuntimeLaravelRust} {
		p := &Project{Runtime: rt, Mount: MountNone}
		if p.MountSetting() != DefaultMountPath || mountLabelValue(p) != "" {
			t.Errorf("runtime %q: setting %q, label %q, want %s and no label", rt, p.MountSetting(), mountLabelValue(p), DefaultMountPath)
		}
	}
}

func TestHostUserOnlyWhenMounted(t *testing.T) {
	asBuilt := &Project{Name: "api", Runtime: RuntimeApp, Mount: MountNone}
	if asBuilt.runsAsHostUser() || asBuilt.execUser() != "" {
		t.Error("an app with nothing mounted should run and exec as its image's user")
	}
	if _, ok := containerEnv(asBuilt)["HOME"]; ok {
		t.Error("an app run as its image's user shouldn't have HOME overridden")
	}

	mounted := &Project{Name: "api", Runtime: RuntimeApp, Mount: MountWorkdir}
	if !mounted.runsAsHostUser() {
		t.Error("an app with its folder mounted should run as the host user")
	}
	if got := containerEnv(mounted)["HOME"]; got != "/tmp" {
		t.Errorf("mounted app HOME = %q, want /tmp", got)
	}
	mounted.Env = map[string]string{"HOME": "/home/dev"}
	if got := containerEnv(mounted)["HOME"]; got != "/home/dev" {
		t.Errorf("HOME set with ingot env = %q, want /home/dev", got)
	}

	if _, ok := containerEnv(&Project{Name: "shop", Runtime: RuntimePHP})["HOME"]; ok {
		t.Error("a PHP project shouldn't get HOME")
	}
}

func TestNormalizeMount(t *testing.T) {
	for in, want := range map[string]string{"/src/": "/src", "/src//app/../app": "/src/app", "none": "none", "workdir": "workdir"} {
		if got := NormalizeMount(in); got != want {
			t.Errorf("NormalizeMount(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLaravelRustOnItsOwnImageChoosesTheMount(t *testing.T) {
	cases := []struct {
		name string
		p    Project
		want string
	}{
		{"PHP ignores a stored mount", Project{Runtime: RuntimePHP, Mount: MountNone}, DefaultMountPath},
		{"Laravel for Rust dev image ignores it", Project{Runtime: RuntimeLaravelRust, ImageType: "prebuilt", Mount: MountNone}, DefaultMountPath},
		{"Laravel for Rust on its Dockerfile keeps it", Project{Runtime: RuntimeLaravelRust, ImageType: "custom", Mount: MountNone}, MountNone},
		{"Laravel for Rust on its Dockerfile, unset", Project{Runtime: RuntimeLaravelRust, ImageType: "custom"}, DefaultMountPath},
		{"an app keeps it", Project{Runtime: RuntimeApp, ImageType: "custom", Mount: MountWorkdir}, MountWorkdir},
	}
	for _, c := range cases {
		if got := c.p.MountSetting(); got != c.want {
			t.Errorf("%s: MountSetting = %q, want %q", c.name, got, c.want)
		}
		if got, want := mountLabelValue(&c.p), map[bool]string{true: c.p.Mount, false: ""}[c.p.ChoosesMount()]; got != want {
			t.Errorf("%s: label = %q, want %q", c.name, got, want)
		}
	}
}

func TestDefaultEnvForLaravelRustOnItsOwnImage(t *testing.T) {
	mounted := &Project{Name: "gps", Runtime: RuntimeLaravelRust, ImageType: "custom", Mount: MountWorkdir}
	if env := defaultEnv(mounted); env["HOME"] != "/tmp" || env["APP_URL"] != "https://gps.test" {
		t.Errorf("own image, folder mounted: %v; want HOME=/tmp and APP_URL", env)
	}
	asBuilt := &Project{Name: "gps", Runtime: RuntimeLaravelRust, ImageType: "custom", Mount: MountNone}
	if env := defaultEnv(asBuilt); env["HOME"] != "" || env["APP_URL"] != "https://gps.test" {
		t.Errorf("own image, as built: %v; want APP_URL only (the image's own user)", env)
	}
	dev := &Project{Name: "gps", Runtime: RuntimeLaravelRust, ImageType: "prebuilt"}
	if env := defaultEnv(dev); env["HOME"] != "" || env["APP_URL"] != "https://gps.test" {
		t.Errorf("dev image: %v; want APP_URL only", env)
	}
}
