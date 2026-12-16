package config

import "testing"

// Any input either fails cleanly or yields a config that passes validation.
func FuzzParse(f *testing.F) {
	f.Add([]byte(minimal + "}"))
	f.Add([]byte(`{"upstreams":[{"name":"a","url":"http://a","models":["x*"]}],"clients":[{"name":"c","key":"k","daily_token_budget":5}]}`))
	f.Add([]byte(`{"health_check":{"interval_ms":-1}}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		c, err := Parse(raw)
		if err != nil {
			return
		}
		if c.validate() != nil || len(c.Upstreams) == 0 || len(c.Clients) == 0 || c.HealthCheck.Interval() <= 0 || c.MaxBodyBytes <= 0 {
			t.Fatalf("Parse accepted an invalid config: %+v", c)
		}
	})
}
