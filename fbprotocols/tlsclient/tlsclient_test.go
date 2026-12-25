package tlsclient

import "testing"

func TestEnvOn(t *testing.T) {
	t.Setenv("TLS_CLIENT", "1")
	if !EnvOn("TLS_CLIENT") {
		t.Fatal("1 must be on")
	}
	t.Setenv("TLS_CLIENT", "off")
	if EnvOn("TLS_CLIENT") {
		t.Fatal("off must be off")
	}
}

func TestFromEnvDisabled(t *testing.T) {
	t.Setenv("TLS_CLIENT", "")
	d, err := FromEnv(Config{})
	if err != nil || d != nil {
		t.Fatalf("d=%v err=%v, want nil/nil", d, err)
	}
}

func TestFromEnvUnknownProfile(t *testing.T) {
	t.Setenv("TLS_CLIENT", "1")
	t.Setenv("TLS_CLIENT_PROFILE", "no_such_browser")
	if _, err := FromEnv(Config{}); err == nil {
		t.Fatal("unknown profile must error")
	}
}
