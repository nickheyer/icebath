package credentials

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// signer returns the SigV4 signer for Bedrock requests made with chain, signing for the region each request host names, or region.
func signer(chain *aws.Chain, region string) func(request *http.Request, body []byte) error {
	return aws.Signer(chain, bedrockconfig.SigningName, region, bedrockconfig.RegionOf)
}

// verify confirms that the credentials of chain reach the Bedrock control plane of region, and returns how many text models it lists.
func verify(ctx context.Context, env httpx.Env, chain *aws.Chain, region string) (int, error) {
	control, err := chain.Endpoint(bedrockconfig.Control, region)
	if err != nil {
		return 0, err
	}
	var reply struct {
		ModelSummaries []struct {
			ModelID string `json:"modelId"`
		} `json:"modelSummaries"`
	}
	client := httpx.Client(env, 15*time.Second)
	address := strings.TrimRight(control.URL, "/") + "/foundation-models?byOutputModality=TEXT"
	if err := aws.Call(ctx, client, "ListFoundationModels", http.MethodGet, address, nil, signer(chain, region), "", &reply); err != nil {
		return 0, err
	}
	return len(reply.ModelSummaries), nil
}
