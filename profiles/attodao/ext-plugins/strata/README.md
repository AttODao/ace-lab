# Strata + PLaMo Drop-In Plugin (`strata`)

Attaches the `strata-acp` local LLM engine (with fail-closed `pre_turn_command` and `health_command` checks), `strata_local` / `strata_local_xxs` optional profiles, the `qwen38-iq3s` and `qwen38-iq3xxs` behavior profiles, and the `plamo-bridge` translation middleware.

## Usage

Validate or run standalone with the CLI:

```bash
ace-lab check-config \
  --config-dir profiles/attodao \
  --base-models-dir examples/models \
  --plugin-dir profiles/attodao/ext-plugins/strata
```

Or attach via NixOS module (`services.ace-lab.plugins`):

```nix
services.ace-lab.plugins = [
  ./profiles/attodao/ext-plugins/strata
];
```

To swap in a custom external Strata setup directory or flake output (e.g., with a custom wake script referenced via `${PLUGIN_DIR}/bin/wake.sh`), replace the path in `--plugin-dir` or `services.ace-lab.plugins` with your external plugin directory.
