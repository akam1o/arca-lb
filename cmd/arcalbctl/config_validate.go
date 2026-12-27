package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	agentconfig "github.com/akam1o/arca-lb/internal/agent/config"
	controllerconfig "github.com/akam1o/arca-lb/internal/controller/v2/config"
	"gopkg.in/yaml.v3"
)

type configValidationResult struct {
	Type   string                   `json:"type"`
	File   string                   `json:"file"`
	Valid  bool                     `json:"valid"`
	Errors []configValidationDetail `json:"errors"`
}

type configValidationDetail struct {
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

type configValidationOutput struct {
	Valid   bool                     `json:"valid"`
	Results []configValidationResult `json:"results"`
}

var (
	yamlUnknownFieldRE = regexp.MustCompile(`line (\d+): field ([A-Za-z0-9_]+) not found in type`)
	yamlLineRE         = regexp.MustCompile(`line (\d+):`)
	duplicateKeyRE     = regexp.MustCompile(`duplicate yaml key "([^"]+)"`)
	dottedFieldRE      = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+|\[\d+\])+`)
	dsnPasswordRE      = regexp.MustCompile(`(://[^:@/\s]+):([^@/\s]+)@`)
	passwordAssignRE   = regexp.MustCompile(`(?i)(password\s*=\s*)\S+`)
)

func cmdConfigValidate(args []string) error {
	fs := flag.NewFlagSet("config validate", flag.ContinueOnError)
	controllerPath := fs.String("controller-config", "", "Controller v2 configuration file")
	agentPath := fs.String("agent-config", "", "Agent v2 configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *controllerPath == "" && *agentPath == "" {
		return fmt.Errorf("--controller-config or --agent-config is required")
	}
	var results []configValidationResult
	if *controllerPath != "" {
		results = append(results, validateControllerConfigFile(*controllerPath))
	}
	if *agentPath != "" {
		results = append(results, validateAgentConfigFile(*agentPath))
	}
	output := configValidationOutput{Valid: true, Results: results}
	for _, result := range results {
		if !result.Valid {
			output.Valid = false
		}
	}
	data, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	if !output.Valid {
		return fmt.Errorf("configuration validation failed")
	}
	return nil
}

func validateControllerConfigFile(path string) configValidationResult {
	result := configValidationResult{Type: "controller", File: path, Errors: []configValidationDetail{}}
	data, err := os.ReadFile(path)
	if err != nil {
		result.Errors = append(result.Errors, configValidationDetail{Field: "file", Message: redactSecrets(fmt.Sprintf("failed to read config file: %v", err), nil)})
		return result
	}
	_, err = controllerconfig.LoadConfig(path)
	if err == nil {
		result.Valid = true
		return result
	}
	result.Errors = validationErrorsFromLoader(data, err)
	return result
}

func validateAgentConfigFile(path string) configValidationResult {
	result := configValidationResult{Type: "agent", File: path, Errors: []configValidationDetail{}}
	data, err := os.ReadFile(path)
	if err != nil {
		result.Errors = append(result.Errors, configValidationDetail{Field: "file", Message: redactSecrets(fmt.Sprintf("failed to read config file: %v", err), nil)})
		return result
	}
	_, err = agentconfig.LoadV2Config(path)
	if err == nil {
		result.Valid = true
		return result
	}
	result.Errors = validationErrorsFromLoader(data, err)
	return result
}

func validationErrorsFromLoader(data []byte, err error) []configValidationDetail {
	secrets := collectYAMLSecrets(data)
	message := err.Error()
	var details []configValidationDetail

	if strings.Contains(message, "yaml: unmarshal errors:") {
		for _, line := range strings.Split(message, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line == "yaml: unmarshal errors:" {
				continue
			}
			field := ""
			if match := yamlUnknownFieldRE.FindStringSubmatch(line); len(match) == 3 {
				lineNo, _ := strconv.Atoi(match[1])
				field = yamlPathForLine(data, lineNo, match[2])
			} else if match := yamlLineRE.FindStringSubmatch(line); len(match) == 2 {
				lineNo, _ := strconv.Atoi(match[1])
				field = yamlPathForLine(data, lineNo, "")
			} else {
				continue
			}
			details = append(details, configValidationDetail{
				Field:   field,
				Message: redactSecrets(line, secrets),
			})
		}
		if len(details) > 0 {
			return details
		}
	}

	if match := duplicateKeyRE.FindStringSubmatch(message); len(match) == 2 {
		return []configValidationDetail{{
			Field:   match[1],
			Message: redactSecrets(message, secrets),
		}}
	}

	field := ""
	if strings.Contains(message, "multiple yaml documents") {
		field = "document"
	} else if strings.Contains(message, "failed to read config file") {
		field = "file"
	} else if match := yamlLineRE.FindStringSubmatch(message); len(match) == 2 {
		lineNo, _ := strconv.Atoi(match[1])
		field = yamlPathForLine(data, lineNo, "")
	}
	if field == "" {
		if match := dottedFieldRE.FindString(message); match != "" {
			field = match
		}
	}
	details = append(details, configValidationDetail{
		Field:   field,
		Message: redactSecrets(message, secrets),
	})
	return details
}

func collectYAMLSecrets(data []byte) []string {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var secrets []string
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, child := range n.Content {
				walk(child)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				keyNode := n.Content[i]
				valueNode := n.Content[i+1]
				if isSecretYAMLKey(keyNode.Value) {
					if valueNode.Kind == yaml.ScalarNode && valueNode.Value != "" {
						if _, ok := seen[valueNode.Value]; !ok {
							seen[valueNode.Value] = struct{}{}
							secrets = append(secrets, valueNode.Value)
						}
					}
				}
				walk(valueNode)
			}
		}
	}
	walk(&node)
	return secrets
}

func isSecretYAMLKey(key string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(key, "_", ""))
	switch normalized {
	case "password", "passwd", "dsn", "token", "secret", "apikey", "accesstoken", "refreshtoken":
		return true
	}
	return strings.Contains(normalized, "password") || strings.Contains(normalized, "secret") || strings.Contains(normalized, "token")
}

func redactSecrets(message string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		message = strings.ReplaceAll(message, secret, "[REDACTED]")
	}
	message = dsnPasswordRE.ReplaceAllString(message, "$1:[REDACTED]@")
	message = passwordAssignRE.ReplaceAllString(message, "${1}[REDACTED]")
	return message
}

func yamlPathForLine(data []byte, line int, key string) string {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return key
	}
	var found string
	var walk func(*yaml.Node, string)
	walk = func(n *yaml.Node, path string) {
		if n == nil || found != "" {
			return
		}
		switch n.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, child := range n.Content {
				walk(child, path)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				keyNode := n.Content[i]
				valueNode := n.Content[i+1]
				childPath := keyNode.Value
				if path != "" {
					childPath = path + "." + keyNode.Value
				}
				if keyNode.Line == line && (key == "" || keyNode.Value == key) {
					found = childPath
					return
				}
				walk(valueNode, childPath)
			}
		}
	}
	walk(&node, "")
	if found != "" {
		return found
	}
	return key
}
