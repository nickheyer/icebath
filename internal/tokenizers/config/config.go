package config

const (
	Key = "tokenizers"
	// The session asks before a model's tokenizer is downloaded, the first time its tokens are counted
	Fetch = Key + ".fetch"
	// The Hugging Face hub, or a mirror of it, tokenizers of open models are downloaded from
	Hub = Key + ".hub"
	// The provider counts a request when no tokenizer of its model is here and a decision needs the number
	AskProvider = Key + ".ask_provider"
)

// The hub tokenizers are fetched from when the settings name none
const HubURL = "https://huggingface.co"
