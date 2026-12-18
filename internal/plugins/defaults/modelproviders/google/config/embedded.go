package config

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"
)

type embeddedConfig struct {
	FallbackVersion    string
	FallbackChangelist string
	ReleaseManifest    string
	ClientID           string
	ClientSecret       string
	CallbackHost       string
	CallbackPort       int
	CallbackPath       string
}

// embedded is the release and OAuth client configuration decrypted from the binary, read on first use.
var embedded = sync.OnceValue(loadEmbeddedConfig)

func loadEmbeddedConfig() embeddedConfig {
	key := []byte{
		0x07, 0xd0, 0xde, 0x8b, 0x0e, 0xc8, 0x95, 0x94,
		0xe2, 0x0a, 0xf8, 0xb8, 0x99, 0x3b, 0x29, 0xff,
		0xd9, 0x72, 0xc0, 0x47, 0xa3, 0x3a, 0xc2, 0xd9,
		0x0c, 0xf2, 0x16, 0x6f, 0x1b, 0x29, 0xd8, 0x23,
	}
	data, err := base64.StdEncoding.DecodeString("XETbqMB9hagEklymIWPcyUuTTrILOhfEJu/fNpsrjTlGtTk8+aWa1bqg4FB0ZqESJCdkvpqqE9cloWR+ZV1hbXuiIeKeC2wacBC9" +
		"bpbkoVDapdPLOCO5iSb3gQZK9O/mdXKTzEln4YB20fYWdYs2eTbqN/TgxK/26v7buZkG0nAhUpqOYENPK+Iahr8WnHFJ/p/tGCG5" +
		"8T/LTA95ZS5Jefc/HzJ8/iNdvsgb7QgzQfCXdG8jH/5eUYZYdJ0NZiC27/dJJn/SA+uUlwkJEoonIrvgK+MkoaGvMJ2UygYkFqL/" +
		"0p8g2QiSWC2+K1nPwmcwO2bVudo0AMysyujfekoLn2/rUEOYGM5c/I2X+K6nuezJamrAqrX1f+OOKfCJCRhUWs/CM2zzHC9jNhTh" +
		"194sEmxygmJ25/NokanU8ZLK3ZUwXyk9Jc+he18kpZBYLD/VXs9gPhmJiK2Qk7FGxvmdC9sk0JdUHQSAVCQ9AHMOGoDbIjg7xRYD" +
		"DZSK7o0uBB24nbVw4dCUucnxtqYojVfXaxissw65gRhTrlnSkpT8p+sAPGPqM5/ooGxVGTitZY0=")
	if err != nil {
		panic(fmt.Errorf("google: decode embedded config: %w", err))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(fmt.Errorf("google: create embedded config cipher: %w", err))
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(fmt.Errorf("google: create embedded config GCM: %w", err))
	}
	if len(data) < gcm.NonceSize()+gcm.Overhead() {
		panic("google: truncated embedded config")
	}
	plaintext, err := gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], nil)
	if err != nil {
		panic(fmt.Errorf("google: decrypt embedded config: %w", err))
	}
	var values embeddedConfig
	if err := json.Unmarshal(plaintext, &values); err != nil {
		panic(fmt.Errorf("google: parse embedded config: %w", err))
	}
	return values
}
