package engine

import (
	"testing"
)

func TestNextPageReadsTheLinkHeader(t *testing.T) {
	link := `<https://hub.example/api/models?cursor=abc>; rel="next", <https://hub.example/api/models?cursor=zzz>; rel="last"`
	if got := nextPage(link); got != "https://hub.example/api/models?cursor=abc" {
		t.Fatalf("the next page is %q", got)
	}
	if got := nextPage(""); got != "" {
		t.Fatalf("an answer without a link has the next page %q", got)
	}
}

func TestChatTask(t *testing.T) {
	for task, chat := range map[string]bool{"": true, "text-generation": true, "image-text-to-text": true, "feature-extraction": false,
		"text-to-speech": false} {
		if chatTask(task) != chat {
			t.Errorf("%q counts as a chat task: %v", task, !chat)
		}
	}
}

func TestStudyProjectorPrefersSixteenBits(t *testing.T) {
	s := &Study{Projectors: []remoteFile{
		{Paths: []string{"proj-a.gguf"}, Size: 900, Head: Head{FileType: "F32", Projector: true}},
		{Paths: []string{"proj-b.gguf"}, Size: 400, Head: Head{FileType: "F16", Projector: true}},
		{Paths: []string{"proj-c.gguf"}, Size: 200, Head: Head{FileType: "Q8_0", Projector: true}},
	}}
	if got := s.Projector(); got == nil || got.Paths[0] != "proj-b.gguf" {
		t.Fatalf("the projector picked is %+v", got)
	}
	if (&Study{}).Projector() != nil {
		t.Fatal("a repository without projectors has one")
	}
}

func TestRecommendTakesTheHubOrder(t *testing.T) {
	fits := []Fit{
		{Offer: Offer{Repo: Repo{ID: "vendor/model-a"}}, Fits: true, Spilled: true, Speed: 50},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-b"}}, Fits: true, Speed: 5},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-c"}}, Fits: true, Speed: 40, Needs: "b2"},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-d"}}, Fits: true, Speed: 30},
		{Offer: Offer{Repo: Repo{ID: "vendor/model-e"}}, Fits: true, Speed: 90},
	}
	recommend(fits)
	for i, f := range fits {
		if f.Recommended != (i == 3) {
			t.Fatalf("%s is recommended: %v", f.Offer.Repo.ID, f.Recommended)
		}
	}
	if fits[3].Reason == "" {
		t.Fatal("the pick has no reason")
	}
}

func TestDraftBuildFitsAnEighthOfTheModel(t *testing.T) {
	builds := []remoteFile{{Paths: []string{"draft-a-f16.gguf"}, Size: 300}, {Paths: []string{"draft-a-q8.gguf"}, Size: 120},
		{Paths: []string{"draft-a-q4.gguf"}, Size: 70}}
	if got := draftBuild(builds, 1000); got.Size != 120 {
		t.Fatalf("the draft build for a model of 1000 bytes is %+v", got)
	}
	if got := draftBuild(builds, 400); got.Size != 70 {
		t.Fatalf("the draft build for a model of 400 bytes is %+v", got)
	}
}
