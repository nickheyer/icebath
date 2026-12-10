package config

const (
	Key = "tokenizers"
	// Fetch prompts before downloading a model's tokenizer on first token count.
	Fetch = Key + ".fetch"
	// Hub sets the Hugging Face hub or mirror URL for open-model tokenizer downloads.
	Hub = Key + ".hub"
	// AskProvider queries the provider's token-counting API before falling back to a local tokenizer.
	AskProvider = Key + ".ask_provider"
)

// HubURL is the default Hugging Face hub URL.
const HubURL = "https://huggingface.co"
