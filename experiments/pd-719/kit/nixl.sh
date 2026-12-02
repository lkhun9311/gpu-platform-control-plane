# The #719 kit's NIXL pins and install, sourced by run.sh and by test/test_nixl_install.sh so both install the same way.
# vLLM 0.34.0 pins nixl == 1.5.2 (requirements/kv_connectors.txt) and runs on CUDA 13 (torch 2.14.0, nvidia-cuda-runtime 13).
# NIXL 1.5.2 ships as two wheels, and vLLM needs both.
# nixl-cu13 holds the CUDA 13 build, but its module is nixl_cu13.
# The pure-Python meta wheel nixl holds the nixl package that vLLM imports (vllm/distributed/nixl_utils.py imports nixl._api).
# The first paid pilot installed only nixl-cu13 and stopped at "No module named 'nixl'".
# Both go in with --no-deps.
# The meta wheel requires nixl-cu12 as well, which this kit never wants.
# The CUDA 13 build requires torch and numpy, which vLLM's install has already brought in the kit.
NIXL_WHEEL=nixl_cu13-1.5.2-cp312-cp312-manylinux_2_28_x86_64.whl
NIXL_WHEEL_URL=https://files.pythonhosted.org/packages/31/90/cfcad1475c05c759a47f14f8edd30ebe77db2b7fae31bcdfa098fa2cfa46/$NIXL_WHEEL
NIXL_SHA256=591eda3f14b72769590cd71b6b46fc5e483ef1b5a90a29a8ff464310c9cf6af2
NIXL_META_WHEEL=nixl-1.5.2-py3-none-any.whl
NIXL_META_URL=https://files.pythonhosted.org/packages/07/25/670a0913285e12d3682520ecb10e50fb4fc01cbbb107e192a6666b6f5731/$NIXL_META_WHEEL
NIXL_META_SHA256=e4ef5e16f60be11622030e23333387bd73101102fc9f62efa1c99021d51550a6

# get_wheel DIR NAME URL SHA256: downloads NAME into DIR unless a copy with that digest is already there.
# The digest is checked after every download.
get_wheel() {
  local f=$1/$2
  if [ ! -f "$f" ] || [ "$(sha256sum "$f" | cut -d' ' -f1)" != "$4" ]; then
    curl -fsSL -o "$f" "$3" || return 1
  fi
  [ "$(sha256sum "$f" | cut -d' ' -f1)" = "$4" ] || { echo "$2: sha256 mismatch" >&2; return 1; }
}

# install_nixl DIR VENV: puts both pinned NIXL wheels into the venv.
install_nixl() {
  get_wheel "$1" "$NIXL_WHEEL" "$NIXL_WHEEL_URL" "$NIXL_SHA256" &&
    get_wheel "$1" "$NIXL_META_WHEEL" "$NIXL_META_URL" "$NIXL_META_SHA256" &&
    VIRTUAL_ENV=$2 uv pip install -q --no-deps "$1/$NIXL_WHEEL" "$1/$NIXL_META_WHEEL"
}
