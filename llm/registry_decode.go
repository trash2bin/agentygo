package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

func LoadRegistry(path string) (Registry, error) {
	file, err := os.Open(path)
	if err != nil {
		return Registry{}, err
	}
	defer func() { _ = file.Close() }()
	return DecodeRegistry(file)
}

func DecodeRegistry(reader io.Reader) (Registry, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return Registry{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var registry Registry
	if err := decoder.Decode(&registry); err != nil {
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		if err == nil {
			return Registry{}, errors.New("decode model registry: multiple JSON values")
		}
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if registry.modelOrder, err = declaredIDs(data, "models"); err != nil {
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if registry.providerOrder, err = declaredIDs(data, "providers"); err != nil {
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if err := registry.Validate(); err != nil {
		return Registry{}, err
	}
	if err := registry.derive(); err != nil {
		return Registry{}, err
	}
	return registry, nil
}

// declaredIDs walks the raw JSON to keep section keys in declaration order (maps lose it).
func declaredIDs(data []byte, section string) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("registry JSON must be an object")
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key == section {
			return objectKeys(dec)
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func objectKeys(dec *json.Decoder) ([]string, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("registry section must be an object")
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("registry key must be a string")
		}
		keys = append(keys, key)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return keys, nil
}
