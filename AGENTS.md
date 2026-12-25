# Project Instructions

## Code Quality & Style

- Follow golang coding style. The conventions of this project are in [devdocs/style_guide.md](/devdocs/style_guide.md).
- Add comments for every function, struct etc. where applicable.
- Write unit tests for every functionality. Goal is at least 90% coverage. The gate in `make cover`, which CI runs, is
  stricter: 100% of statements.

## Checks

- Before you finish: `make lint` and `make cover`. For changes in behaviour also `make e2e`, which needs containers.
- `make` lists all commands. See [devdocs/testing.md](/devdocs/testing.md).

## Documentation

- Start with the architecture in [devdocs/README.md](/devdocs/README.md).
- [devdocs/api.md](/devdocs/api.md) is the wire contract. Do not change what it promises by accident.
- Update the docs together with the code.
