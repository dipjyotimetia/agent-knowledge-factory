// Package embeddings is the pluggable embedding provider.
//
// Hashing is local and is the provider tests use. OpenAICompatible posts to an
// OpenAI-compatible /embeddings endpoint, so the same client talks to OpenAI,
// Azure OpenAI, Ollama or vLLM. The base URL, model and dimensions are
// configuration. No provider is enabled until the operator sets one and names
// a data policy. Text that matches a secret rule is not sent.
package embeddings
