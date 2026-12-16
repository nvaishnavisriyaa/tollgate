package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const minimal = `{"upstreams":[{"name":"a","url":"http://a:1"}],"clients":[{"name":"c","key":"k"}]`

func TestDefaults(t *testing.T) {
	c, err := Load(write(t, minimal+`,"rate_limit":{"rps":3,"burst":4}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.MaxBodyBytes != 1<<20 || c.HealthCheck.Path != "/v1/models" ||
		c.HealthCheck.Interval().Seconds() != 2 || c.HealthCheck.UnhealthyThreshold != 2 {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if c.Clients[0].RPS != 3 || c.Clients[0].Burst != 4 {
		t.Fatalf("client should inherit the default rate limit: %+v", c.Clients[0])
	}
}

func TestKeyFromEnv(t *testing.T) {
	t.Setenv("TOLLGATE_TEST_KEY", "from-env")
	c, err := Load(write(t, `{"upstreams":[{"name":"a","url":"http://a:1"}],"clients":[{"name":"c","key_env":"TOLLGATE_TEST_KEY"}]}`))
	if err != nil || c.Clients[0].Key != "from-env" {
		t.Fatalf("key_env not read: %v %+v", err, c)
	}
}

func TestShippedConfigsLoad(t *testing.T) {
	files, _ := filepath.Glob("../../configs/*.json")
	if len(files) == 0 {
		t.Fatal("no configs found")
	}
	for _, f := range files {
		if _, err := Load(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"unknown field":      `{"upstream":[],` + minimal[1:] + `}`,
		"no upstreams":       `{"clients":[{"name":"c","key":"k"}]}`,
		"no clients":         `{"upstreams":[{"name":"a","url":"http://a:1"}]}`,
		"relative url":       `{"upstreams":[{"name":"a","url":"a:1"}],"clients":[{"name":"c","key":"k"}]}`,
		"bad scheme":         `{"upstreams":[{"name":"a","url":"ftp://a"}],"clients":[{"name":"c","key":"k"}]}`,
		"duplicate upstream": `{"upstreams":[{"name":"a","url":"http://a"},{"name":"a","url":"http://b"}],"clients":[{"name":"c","key":"k"}]}`,
		"unnamed upstream":   `{"upstreams":[{"url":"http://a"}],"clients":[{"name":"c","key":"k"}]}`,
		"bad strategy":       minimal + `,"strategy":"random"}`,
		"negative interval":  minimal + `,"health_check":{"interval_ms":-1}}`,
		"bad health path":    minimal + `,"health_check":{"path":"models"}}`,
		"negative body":      minimal + `,"max_body_bytes":-5}`,
		"negative rps":       minimal + `,"rate_limit":{"rps":-1}}`,
		"duplicate key":      `{"upstreams":[{"name":"a","url":"http://a"}],"clients":[{"name":"c","key":"k"},{"name":"d","key":"k"}]}`,
		"missing key":        `{"upstreams":[{"name":"a","url":"http://a"}],"clients":[{"name":"c"}]}`,
		"unnamed client":     `{"upstreams":[{"name":"a","url":"http://a"}],"clients":[{"key":"k"}]}`,
		"bad model pattern":  `{"upstreams":[{"name":"a","url":"http://a","models":["nv*/x"]}],"clients":[{"name":"c","key":"k"}]}`,
		"empty client model": `{"upstreams":[{"name":"a","url":"http://a"}],"clients":[{"name":"c","key":"k","models":[""]}]}`,
		"duplicate client":   `{"upstreams":[{"name":"a","url":"http://a"}],"clients":[{"name":"c","key":"k1"},{"name":"c","key":"k2"}]}`,
		"key with space":     `{"upstreams":[{"name":"a","url":"http://a"}],"clients":[{"name":"c","key":"k 1"}]}`,
		"interval too fast":  minimal + `,"health_check":{"interval_ms":5}}`,
		"bad listen":         minimal + `,"listen":"8080"}`,
		"negative budget":    `{"upstreams":[{"name":"a","url":"http://a"}],"clients":[{"name":"c","key":"k","daily_token_budget":-1}]}`,
	}
	for name, body := range cases {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := Load(write(t, minimal+"}")); err != nil {
		t.Fatalf("minimal config should load: %v", err)
	}
	if _, err := Load("does-not-exist.json"); err == nil || !strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("missing file: %v", err)
	}
}
