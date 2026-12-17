#!/bin/sh
set -e

mkdir -p ./test

make_key_pair() {
    name="$1"
    openssl genrsa -out "./test/.${name}_private.pem.tmp" 2048
    openssl rsa -in "./test/.${name}_private.pem.tmp" -pubout -out "./test/.${name}.pem.tmp"
    chmod 444 "./test/.${name}_private.pem.tmp" "./test/.${name}.pem.tmp"
    mv "./test/.${name}_private.pem.tmp" "./test/${name}_private.pem"
    mv "./test/.${name}.pem.tmp" "./test/${name}.pem"
}

# Key pair mock_auth.py signs the passport-scoped access token with. DOA verifies it against
# the public half via PASSPORT_PUBLIC_KEY_PATH; mock_auth.py reads the private half back to sign.
make_key_pair passport

# Separate key pair for visa tokens -- in a real deployment visas and the passport-scoped access
# token are normally issued by different keys.
make_key_pair visa

echo "AAI key pairs created successfully"
