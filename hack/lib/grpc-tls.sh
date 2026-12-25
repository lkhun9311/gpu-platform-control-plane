# shellcheck shell=bash
# Issues the certificate the control API's gRPC port serves in a rehearsal, from a CA of the run's own.
#
# A cluster that lives for one run needs no certificate manager for it; a lasting one gets its certificate from
# cert-manager, as services/control-api/README.md describes.
#
# The CA's key stays in the caller's private directory and is never put in a cluster, so nothing there can issue a
# second certificate the clients would trust.
#
# Like the other files here it never calls `set`, never `cd`s and installs no traps: those belong to the caller.

# grpc_tls_ca DIR: makes DIR/ca.crt, which clients trust, and DIR/ca.key.
grpc_tls_ca() {
  (
    umask 077
    openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1/ca.key" 2>/dev/null &&
      openssl req -x509 -new -key "$1/ca.key" -days 2 -subj "/CN=control-api rehearsal CA" \
        -addext "keyUsage=critical,keyCertSign" -out "$1/ca.crt"
  )
}

# grpc_tls_cert DIR NAME...: makes DIR/tls.crt and DIR/tls.key for the DNS names, signed by DIR's CA.
# Called again it makes a new key and certificate from the same CA, which is a rotation no client notices.
grpc_tls_cert() {
  local dir=$1 sans
  shift
  [ $# -gt 0 ] || { echo "grpc-tls: no name given for the certificate" >&2; return 2; }
  sans=$(printf ',DNS:%s' "$@")
  (
    umask 077
    printf 'subjectAltName=%s\nextendedKeyUsage=serverAuth\nbasicConstraints=critical,CA:FALSE\n' "${sans#,}" > "$dir/tls.ext" &&
      openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$dir/tls.key" 2>/dev/null &&
      openssl req -new -key "$dir/tls.key" -subj "/CN=$1" -out "$dir/tls.csr" &&
      openssl x509 -req -in "$dir/tls.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -set_serial "0x$(openssl rand -hex 16)" \
        -days 1 -extfile "$dir/tls.ext" -out "$dir/tls.crt" 2>/dev/null
  )
}
