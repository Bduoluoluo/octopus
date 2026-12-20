package tokenizer

import (
	"sync"

	"github.com/tiktoken-go/tokenizer/codec"
)

// Count only reads the vocabulary and the compiled expression. Keep the codec
// private so other uses (notably Decode's lazy reverse map) cannot mutate it.
var counter = sync.OnceValue(codec.NewO200kBase)

func CountTokens(content, model string) int {
	tc, err := counter().Count(content)
	if err != nil {
		return 0
	}
	return tc
}
