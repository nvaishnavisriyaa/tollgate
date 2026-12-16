package gateway

import "time"

// maxSeries caps how many distinct model names the token metrics track;
// further names are counted as "other".
const maxSeries = 1000

// bodyReadTimeout bounds how long a client may take to send its request body.
const bodyReadTimeout = 30 * time.Second

// clientOnlyHeaders are removed before a request goes upstream: the gateway
// key, and headers a client could use to send its own credentials or choose
// the provider account's organization or project. Accept-Encoding is removed
// so the gateway's transport negotiates compression and hands it plain bodies
// to scan for usage; the client gets an uncompressed response.
var clientOnlyHeaders = []string{
	"Authorization", "Proxy-Authorization", "Cookie",
	"X-Api-Key", "Api-Key", "OpenAI-Organization", "OpenAI-Project",
	"Accept-Encoding",
}
