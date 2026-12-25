# Style Guide

This document outlines the coding standards and conventions for the NimbusDb project.

## Naming Conventions

- **Folder names** (packages): Use lowercase, short names without underscores. Multi-word names should be concatenated (e.g., `httputil`, `filepath`). Prefer singular forms.
- **File names**: Use `snake_case`
- **Variables**: Use `camelCase`
- **Methods**:
  - `PascalCase` for exported methods
  - `camelCase` for unexported methods
- **Structs**:
  - `PascalCase` for exported structs
  - `camelCase` for unexported structs

> Note: go automatically decides if a method (or struct) is exported or not based on first letter being upper case or lower case.

## Comment Conventions

All exported functions, structs, and fields should have documentation comments following this format:

### Function Comments

```go
// Load builds the configuration: defaults first, then the YAML file, then environment variables.
// It validates the result and logs it without secrets. Invalid environment variables and
// invalid values are reported together. Errors never contain secrets.
//
// params:
//   - path: The path to the YAML configuration file, which must exist. If empty,
//     DefaultConfigPath is used if that file exists.
//
// return:
//   - *Config: The loaded configuration struct.
//   - error: An error if the configuration could not be loaded or is invalid.
func Load(path string) (*Config, error) {
    // ...
}
```

**Format guidelines:**

- Start with a sentence describing what the function does (beginning with the function name)
- Add additional sentences explaining behavior, edge cases, or important details
- Use a blank line (`//`) to separate the description from the params/return sections
- Document all parameters in a `params:` section with bullet points
- Document all return values in a `return:` section with bullet points
- Use single-line comments (`//`) for documentation comments

### Struct Comments

```go
// Config holds the configuration for NimbusDb, loaded from a YAML file and
// environment variables. Environment variables take precedence over the file.
type Config struct {
    // ShardCount is the total number of shards in the cluster.
    // Must be between MinShardCount and MaxShardCount. Env: SHARD_COUNT.
    ShardCount int `yaml:"shardCount"`
}
```

**Format guidelines:**

- Start with the struct name and describe what it represents
- Document fields with comments placed directly above each field
- Explain constraints, defaults, or important behavior for fields

### Other Comments

- Give unexported functions a comment too. The params and return sections are optional there.
- Explain why something is done, not what the next line does.

## Code Conventions

`make lint` checks most of these (rules in [`.golangci.yml`](../.golangci.yml)):

- Format with `gofmt`.
- No package-level state that changes at runtime. Pass dependencies in.
- Only `main` ends the process. Everything else returns errors.
- Match errors with `errors.Is` and `errors.As`, never by their text.
- Every `//nolint` names the linter and gives a reason.
- Error texts for clients never contain library errors, host names or URLs. Those go to the log, but secrets never do.

## Tests

- Write unit tests for every functionality. `make cover` must pass, see [Testing](testing.md#coverage).
- A test for a fix must fail without the fix.
- Do not wait with sleeps, and do not use outside services or fixed ports.

## Commit Messages

Use [Conventional Commits](https://www.conventionalcommits.org). They decide the next version when `main` is released:

| Commit | Version |
| --- | --- |
| `feat!: ...`, `fix(api)!: ...` or a `BREAKING CHANGE:` footer | major |
| `feat: ...` or `feat(scope): ...` | minor |
| everything else | patch |

## Documentation

A change to the API, a setting or a metric also changes [api.md](api.md), [config.md](config.md) or
[metrics.md](metrics.md) in the same pull request. State each fact in one place and link to it from others.

Links between files of this repository are relative to the file they are in (`../compose.yaml`, not `/compose.yaml`), because
editors do not open the others. `make lint` checks them.
