"""The #719 kit's NIXL gate: NIXL imports the way vLLM 0.34.0 imports it, or the kit stops before any engine starts.

  python -I nixl_check.py          the nixl package and the names vLLM takes from it
  python -I nixl_check.py --vllm   also vLLM's own loader, which resolves to None instead of failing when NIXL is missing

run.sh runs it with --vllm on the instance.
test/test_nixl_install.sh runs it without --vllm in a throwaway venv, since vLLM itself is not installed offline.
"""

import sys


def main():
    # vllm/distributed/nixl_utils.py imports nixl._api for nixl_agent and nixl_agent_config.
    # It imports nixl._bindings for nixlXferTelemetry.
    import nixl
    from nixl._api import nixl_agent, nixl_agent_config
    from nixl._bindings import nixlXferTelemetry

    print(f"nixl={nixl.__file__} backend={nixl_agent.__module__}")
    for name, value in (("nixl_agent", nixl_agent), ("nixl_agent_config", nixl_agent_config),
                        ("nixlXferTelemetry", nixlXferTelemetry)):
        if value is None:
            sys.exit(f"{name} is None")
    if "--vllm" in sys.argv[1:]:
        # vLLM's loader logs "NIXL is not available" and returns None on an ImportError, so an engine would start without it.
        from vllm.distributed import nixl_utils

        if not nixl_utils.is_nixl_available():
            sys.exit("vLLM does not find the nixl package")
        nixl_utils.check_nixl_version("1.5.2")
        for name in ("NixlWrapper", "nixl_agent_config"):
            if getattr(nixl_utils, name) is None:
                sys.exit(f"vLLM resolves {name} to None")
        print("vllm nixl_utils: NixlWrapper and nixl_agent_config resolve")


if __name__ == "__main__":
    main()
