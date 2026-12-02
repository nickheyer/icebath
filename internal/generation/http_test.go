package generation

import "testing"

// A failure says the start of an address a setting writes with a reference as it is written
func TestAFailureIsSaidAsWritten(t *testing.T) {
	failure := &Failure{Kind: "request", Error: `OpenRouter request failed: Post "https://10.1.2.3/v1/images": connect: refused`,
		Message: "at https://10.1.2.3/v1"}
	said := failure.Said("https://10.1.2.3/v1", "${ROUTER}")
	if said.Error != `OpenRouter request failed: Post "${ROUTER}/images": connect: refused` || said.Message != "at ${ROUTER}" {
		t.Fatalf("the failure says %+v", said)
	}
	if failure.Said("https://10.1.2.3/v1", "https://10.1.2.3/v1") != failure {
		t.Fatal("an address written as it is changed the failure")
	}
	var none *Failure
	if none.Said("a", "b") != nil {
		t.Fatal("no failure became one")
	}
}
