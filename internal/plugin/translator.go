package plugin

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/typedock/typedock/internal/i18n"
)

const translatorCapability = "translator"
const maxTranslationBytes = 256 << 10

func callTranslator(ctx context.Context, fn contextPayloadHandler, payload map[string]any) (any, error) {
	input, err := translationFields(payload)
	if err != nil {
		return nil, fmt.Errorf("translator input: %w", err)
	}
	for _, key := range []string{"from", "to"} {
		locale, _ := payload[key].(string)
		code := i18n.Normalize(locale)
		if code == "" {
			return nil, fmt.Errorf("translator input: %s must be a locale code", key)
		}
		input[key] = code
	}
	raw, err := fn(ctx, input)
	if err != nil {
		return nil, err
	}
	output, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("translator must return an object")
	}
	result, err := translationFields(output)
	if err != nil {
		return nil, fmt.Errorf("translator output: %w", err)
	}
	return result, nil
}

func translationFields(payload map[string]any) (map[string]any, error) {
	out := make(map[string]any, 3)
	remaining := maxTranslationBytes
	for _, key := range []string{"title", "body_markdown", "excerpt"} {
		value, ok := payload[key].(string)
		if !ok {
			return nil, fmt.Errorf("%s must be a string", key)
		}
		remaining -= len(value)
		if remaining < 0 {
			return nil, errors.New("text exceeds 256 KiB")
		}
		if !utf8.ValidString(value) {
			return nil, fmt.Errorf("%s must be UTF-8", key)
		}
		out[key] = value
	}
	return out, nil
}
