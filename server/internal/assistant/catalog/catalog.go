// Package catalog is the generative UI catalog of the assistant as the server sees it: the JSON Schema of the
// show_ui spec and of the ask_user input, and the catalog prompt. packages/assistant generates the files
// (bun run generate); `just assistant-catalog-check` fails when they are stale.
package catalog

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
)

var (
	//go:embed catalog.schema.json
	specSchemaJSON []byte
	//go:embed ask_user.schema.json
	askUserSchemaJSON []byte
	// Prompt explains show_ui and lists the components and actions; the system prompt includes it.
	//go:embed catalog.prompt.md
	Prompt string
)

// MaxElements is the most elements a show_ui spec may have (maxElements in packages/assistant).
const MaxElements = 200

var specSchema, askUserSchema = resolve(specSchemaJSON), resolve(askUserSchemaJSON)

func resolve(raw []byte) *jsonschema.Resolved {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		panic("catalog: " + err.Error())
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic("catalog: " + err.Error())
	}
	return resolved
}

func decode(raw json.RawMessage) (any, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errors.New("not JSON")
	}
	return value, nil
}

// Validate checks a show_ui spec: the schema of each element, then that root and every child name an element.
// It is validateSpec of packages/assistant.
func Validate(spec json.RawMessage) error {
	value, err := decode(spec)
	if err != nil {
		return err
	}
	if err := specSchema.Validate(value); err != nil {
		return err
	}
	var tree struct {
		Root     string `json:"root"`
		Elements map[string]struct {
			Children []string `json:"children"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(spec, &tree); err != nil {
		return err
	}
	if len(tree.Elements) > MaxElements {
		return fmt.Errorf("spec: at most %d elements", MaxElements)
	}
	if _, ok := tree.Elements[tree.Root]; !ok {
		return fmt.Errorf("root: no element %s", tree.Root)
	}
	for key, element := range tree.Elements {
		for _, child := range element.Children {
			if _, ok := tree.Elements[child]; !ok {
				return fmt.Errorf("elements.%s.children: no element %s", key, child)
			}
		}
	}
	return nil
}

// ValidateAskUser checks the input of an ask_user call against its schema.
func ValidateAskUser(input json.RawMessage) error {
	value, err := decode(input)
	if err != nil {
		return err
	}
	if err := askUserSchema.Validate(value); err != nil {
		return err
	}
	// each name keys one value of the answer: two fields of one name would share it (a JSON schema cannot say so)
	var form struct {
		Fields []struct {
			Name string `json:"name"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(input, &form); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, field := range form.Fields {
		if seen[field.Name] {
			return fmt.Errorf("two fields are named %q: each field needs its own name", field.Name)
		}
		seen[field.Name] = true
	}
	return nil
}

// AskUserSchema is the input schema of ask_user.
func AskUserSchema() json.RawMessage { return askUserSchemaJSON }
