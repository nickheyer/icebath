package generation

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// TestOpenAIKeepsTheKeyOnItsOrigin checks that the OpenAI client sends the key and its extra headers to BaseURL and to a redirect on the
// same origin, that a job post redirected to another port or host ends as an API error before the other server gets anything, and that
// a video download redirected to another origin reaches it without the key, the extra headers and the Referer
func TestOpenAIKeepsTheKeyOnItsOrigin(t *testing.T) {
	o := serve(t)
	client := OpenAI{BaseURL: o.home + "/v1", Key: "key-a", Headers: map[string]string{"OpenAI-Organization": "org-a"},
		Env: func(string) string { return "" }}
	keyed := func(h hop) bool {
		return h.header.Get("Authorization") == "Bearer key-a" && h.header.Get("OpenAI-Organization") == "org-a"
	}
	for _, c := range o.cases() {
		o.route(http.StatusTemporaryRedirect, c.to)
		_, err := client.CreateVideo(context.Background(), map[string]any{"prompt": "words"})
		hops := o.taken()
		if len(hops) == 0 || hops[0].path != "/v1/videos" || hops[0].body != `{"prompt":"words"}` || !keyed(hops[0]) {
			t.Fatalf("%s: the job post came in the form %+v", c.name, hops)
		}
		refused, isAPI := errors.AsType[*APIError](err)
		switch {
		case c.kept && (err != nil || len(hops) != 2 || hops[1].method != http.MethodPost || hops[1].body != hops[0].body || !keyed(hops[1])):
			t.Errorf("%s: the job post on the origin came to %+v: %v", c.name, hops, err)
		case !c.kept && (!isAPI || refused.Status != http.StatusTemporaryRedirect || len(hops) != 1 || err.Error() != "Error code 307: "+
			"the service redirected the request to "+c.to+" on another origin, which never gets the request body or the credentials"):
			t.Errorf("%s: the job post bound for another origin came to %+v: %v", c.name, hops, err)
		}

		o.route(http.StatusFound, c.to)
		data, err := client.Content(context.Background(), "job-a")
		hops = o.taken()
		if err != nil || string(data) != "{}" || len(hops) != 2 || hops[0].path != "/v1/videos/job-a/content" || !keyed(hops[0]) {
			t.Fatalf("%s: the download answered %q after %+v: %v", c.name, data, hops, err)
		}
		next := hops[1]
		if next.path != "/next" || next.header.Get("Accept") != "application/binary" || keyed(next) != c.kept {
			t.Errorf("%s: the download redirect came in the form %+v", c.name, next)
		}
		if !c.kept && (next.header.Get("Authorization") != "" || next.header.Get("OpenAI-Organization") != "" || next.referer != "" ||
			next.header.Get("X-Stainless-Retry-Count") != "") {
			t.Errorf("%s: the download host on another origin got %+v", c.name, next)
		}
	}
}
