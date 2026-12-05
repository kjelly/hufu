package main

import (
	"fmt"
	"regexp"
	"strings"
)

// Ollama model-name rules, mirrored from ollama/types/model/name.go and
// ollama/internal/modelref. The evidence action runs in an interpreter that
// cannot import Ollama, so the rules it needs live here.
var (
	ollamaHostPart      = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:-]{0,349}$`)
	ollamaNamespacePart = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]{0,79}$`)
	ollamaNamePart      = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,79}$`)
	ollamaDigestRef     = regexp.MustCompile(`(?i)^(sha256[:-])?[0-9a-f]{12,64}$`)
	ollamaDigestRunner  = regexp.MustCompile(`(?i)^(mlx|mlxrunner|ggml|llamacpp|llama\.cpp|llama-cpp|llama_cpp):`)
)

// reviewModelIdentity returns the model a backend resolves a selector to.
// Other backends keep model identifiers exact, since their providers may
// treat case as significant.
func reviewModelIdentity(backend, model string) (string, error) {
	if backend != "ollama" {
		return backend + "/" + model, nil
	}
	identity, err := ollamaModelIdentity(model)
	if err != nil {
		return "", err
	}
	return backend + "/" + identity, nil
}

// ollamaModelIdentity resolves a selector the way Ollama does before lookup.
// It drops an explicit :local, :cloud or -cloud source suffix and a protocol
// scheme, fills the default host, namespace and tag, treats ollama.com as the
// default public host, and compares without case. A local or cloud source
// still runs the same model, so the source is not part of the identity.
// Digest references, bare or default-qualified such as
// "library/sha256-<hex>:latest", name a local blob that cannot be matched to
// a model name offline, so they are rejected along with names Ollama would
// not accept.
func ollamaModelIdentity(model string) (string, error) {
	base, explicit := stripOllamaSource(model)
	if explicit {
		if _, nested := stripOllamaSource(base); nested {
			return "", fmt.Errorf("%q combines Ollama :local and :cloud sources", model)
		}
	}
	digestErr := fmt.Errorf("%q is an Ollama digest reference; name the model and tag instead", model)
	if strings.Contains(base, "@") || ollamaDigestRef.MatchString(base) {
		return "", digestErr
	}
	if prefix := ollamaDigestRunner.FindString(base); prefix != "" && ollamaDigestRef.MatchString(base[len(prefix):]) {
		return "", digestErr
	}
	host, namespace, name, tag := "registry.ollama.ai", "library", base, "latest"
	if index := strings.LastIndex(name, ":"); index > strings.LastIndex(name, "/") {
		name, tag = name[:index], name[index+1:]
	}
	if parts := strings.Split(name, "/"); len(parts) > 1 {
		name = parts[len(parts)-1]
		namespace = parts[len(parts)-2]
		if len(parts) > 2 {
			host = strings.Join(parts[:len(parts)-2], "/")
			if _, after, ok := strings.Cut(host, "://"); ok {
				host = after
			}
		}
	}
	if !ollamaHostPart.MatchString(host) || !ollamaNamespacePart.MatchString(namespace) ||
		!ollamaNamePart.MatchString(name) || !ollamaNamePart.MatchString(tag) {
		return "", fmt.Errorf("%q is not a valid Ollama model name", model)
	}
	host, namespace, name, tag = strings.ToLower(host), strings.ToLower(namespace), strings.ToLower(name), strings.ToLower(tag)
	if host == "ollama.com" {
		host = "registry.ollama.ai"
	}
	// Ollama also reads a default-qualified name as a digest reference
	// (manifest.ResolveDigestReferenceName), so check the parsed model too.
	if host == "registry.ollama.ai" && namespace == "library" && tag == "latest" && ollamaDigestRef.MatchString(name) {
		return "", digestErr
	}
	return host + "/" + namespace + "/" + name + ":" + tag, nil
}

// stripOllamaSource mirrors modelref.parseSourceSuffix: it removes a final
// :local or :cloud suffix, or the -cloud ending of a tag.
func stripOllamaSource(model string) (string, bool) {
	index := strings.LastIndex(model, ":")
	if index < 0 {
		return model, false
	}
	suffix := strings.ToLower(model[index+1:])
	switch {
	case suffix == "local" || suffix == "cloud":
		return model[:index], true
	case !strings.Contains(suffix, "/") && strings.HasSuffix(suffix, "-cloud"):
		return model[:len(model)-len("-cloud")], true
	}
	return model, false
}
