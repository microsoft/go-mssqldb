package msdsn

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseURLWithIPv6Host(t *testing.T) {
	for _, tc := range []struct {
		dsn  string
		host string
		port uint64
	}{
		{"sqlserver://sa:pw@[::1]", "::1", 0},
		{"sqlserver://sa:pw@[::1]/INST", "::1", 0},
		{"sqlserver://sa:pw@[2001:db8::5]?database=x", "2001:db8::5", 0},
		{"sqlserver://sa:pw@[fe80::1%25eth0]", "fe80::1%eth0", 0},
		{"sqlserver://sa:pw@[::1]:1433", "::1", 1433},
		{"server=::1;user id=sa;password=pw", "::1", 0},
		{"sqlserver://sa:pw@10.0.0.1", "10.0.0.1", 0},
	} {
		t.Run(tc.dsn, func(t *testing.T) {
			config, err := Parse(tc.dsn)
			if !assert.NoError(t, err) {
				return
			}
			assert.Equal(t, tc.host, config.Host, "host")
			assert.Equal(t, tc.port, config.Port, "port")

			u := config.URL()
			again, err := Parse(u.String())
			if !assert.NoError(t, err, u.String()) {
				return
			}
			assert.Equal(t, tc.host, again.Host, "host after round trip")
			assert.Equal(t, tc.port, again.Port, "port after round trip")
		})
	}
}
