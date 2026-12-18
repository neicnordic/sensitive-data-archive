"""Mock OAUTH2 aiohttp.web server."""

from aiohttp import web
from authlib.jose import jwt, JsonWebKey
import os
import time

def read_file_with_retry(path, timeout=30):
    """Read a file written by ./0.make_auth_keys.sh, which runs as a separate, concurrently
    started container and may not have written it yet."""
    deadline = time.monotonic() + timeout
    while True:
        try:
            with open(path, 'rb') as f:
                return f.read()
        except FileNotFoundError:
            if time.monotonic() > deadline:
                raise
            time.sleep(0.2)


def load_signing_key(private_key_path, kid):
    """Load the private key ./0.make_auth_keys.sh generated, and return it alongside its public
    JWK, derived from the same key material so the /jwk endpoint always matches what actually
    signs the tokens."""
    private_key_pem = read_file_with_retry(private_key_path)
    private_key_obj = JsonWebKey.import_key(private_key_pem, {'kty': 'RSA', 'kid': kid, 'use': 'sig'})
    public_jwk = JsonWebKey.import_key(private_key_obj.get_public_key(), {'kty': 'RSA', 'kid': kid, 'use': 'sig'}).as_dict()
    return private_key_obj, public_jwk


def generate_token():
    """Generate the JWT tokens used by the tests, signed with the key pairs ./0.make_auth_keys.sh
    generates."""
    issuer_url = os.getenv('ISSUER_URL', 'http://localhost:8000')

    passport_key, passport_jwk = load_signing_key('/test/passport_private.pem', 'rsa1')
    visa_key, visa_jwk = load_signing_key('/test/visa_private.pem', 'rsa2')

    # we set no `exp` and other claims as they are optional in a real scenario these should be set
    # See available claims here: https://www.iana.org/assignments/jwt/jwt.xhtml
    # the important claim is the "authorities"
    passport_header = {
        "jku": f"{issuer_url}/jwk",
        "kid": "rsa1",
        "alg": "RS256",
        "typ": "JWT"
    }
    visa_header = {
        "jku": f"{issuer_url}/jwk",
        "kid": "rsa2",
        "alg": "RS256",
        "typ": "JWT"
    }
    passport_scoped_access_token_payload = {
        "sub": "requester@elixir-europe.org",
        "aud": ["aud2", "aud3"],
        "azp": "azp",
        "scope": "openid ga4gh_passport_v1",
        "iss": f"{issuer_url}/",
        "exp": 9999999999,
        "iat": 1561621913,
        "jti": "6ad7aa42-3e9c-4833-bd16-765cb80c2102"
    }
    empty_payload = {
        "sub": "requester@elixir-europe.org",
        "iss": f"{issuer_url}/",
        "exp": 99999999999,
        "iat": 1547794655,
        "jti": "6ad7aa42-3e9c-4833-bd16-765cb80c2102"
    }
    # Craft 5 visas, 2 for bona fide status and 3 for dataset permissions.
    # Each one carries a single "ga4gh_visa_v1" claim; they are bundled into
    # a passport only later, as the "ga4gh_passport_v1" array in userinfo().
    # visa for bona fide: terms
    visa_terms = {
        "iss": f"{issuer_url}/",
        "sub": "requester@elixir-europe.org",
        "ga4gh_visa_v1": {
            "type": "AcceptedTermsAndPolicies",
            "value": "https://doi.org/10.1038/s41431-018-0219-y",
            "source": "https://ga4gh.org/duri/no_org",
            "by": "dac",
            "asserted": 1568699331
        },
        "iat": 1571144438,
        "exp": 99999999999,
        "jti": "bed0aff9-29b1-452c-b776-a6f2200b6db1"
    }
    # visa for bona fide: status
    visa_status = {
        "iss": f"{issuer_url}/",
        "sub": "requester@elixir-europe.org",
        "ga4gh_visa_v1": {
            "type": "ResearcherStatus",
            "value": "https://doi.org/10.1038/s41431-018-0219-y",
            "source": "https://ga4gh.org/duri/no_org",
            "by": "peer",
            "asserted": 1568699331
        },
        "iat": 1571144438,
        "exp": 99999999999,
        "jti": "722ddde1-617d-4651-992d-f0fdde77bf29"
    }
    # visa for dataset permissions 1
    visa_dataset1 = {
        "iss": f"{issuer_url}/",
        "sub": "requester@elixir-europe.org",
        "ga4gh_visa_v1": {
            "type": "ControlledAccessGrants",
            "value": "https://www.ebi.ac.uk/ega/urn:hg:1000genome:controlled",
            "source": "https://ga4gh.org/duri/no_org",
            "by": "self",
            "asserted": 1568699331
        },
        "iat": 1571144438,
        "exp": 99999999999,
        "jti": "d1d7b521-bd6b-433d-b2d5-3d874aab9d55"
    }
    # visa for dataset permissions 2
    visa_dataset2 = {
        "iss": f"{issuer_url}/",
        "sub": "requester@elixir-europe.org",
        "ga4gh_visa_v1": {
            "type": "ControlledAccessGrants",
            "value": "https://www.ebi.ac.uk/ega/EGAD00010000919",
            "source": "https://ga4gh.org/duri/no_org",
            "by": "dac",
            "asserted": 1568699331
        },
        "iat": 1571144438,
        "exp": 99999999999,
        "jti": "9fa600d6-4148-47c1-b708-36c4ba2e980e"
    }
    visa_dataset_gdi = {
        "iss": f"{issuer_url}/",
        "sub": "requester@elixir-europe.org",
        "ga4gh_visa_v1": {
            "type": "ControlledAccessGrants",
            "value": "https://www.ebi.ac.uk/ega/GDI-NO-10001",
            "source": "https://ga4gh.org/duri/no_org",
            "by": "dac",
            "asserted": 1568699331
        },
        "iat": 1571144438,
        "exp": 99999999999,
        "jti": "2b322848-506b-492c-914f-47f9da967cdd"
    }
    # visa for dataset permissions 3: a dataset that is only 'registered', not yet 'released',
    # used to verify that export is rejected on release status even with a valid grant
    visa_dataset_not_released = {
        "iss": f"{issuer_url}/",
        "sub": "requester@elixir-europe.org",
        "ga4gh_visa_v1": {
            "type": "ControlledAccessGrants",
            "value": "https://www.ebi.ac.uk/ega/EGAD00010000921",
            "source": "https://ga4gh.org/duri/no_org",
            "by": "dac",
            "asserted": 1568699331
        },
        "iat": 1571144438,
        "exp": 99999999999,
        "jti": "3c441f9a-6c3d-4b2e-9c1a-5f2d7e8b9c10"
    }
    passport_scoped_access_token_encoded = jwt.encode(passport_header, passport_scoped_access_token_payload, passport_key).decode('utf-8')
    empty_encoded = jwt.encode(passport_header, empty_payload, passport_key).decode('utf-8')
    visa_terms_encoded = jwt.encode(visa_header, visa_terms, visa_key).decode('utf-8')
    visa_status_encoded = jwt.encode(visa_header, visa_status, visa_key).decode('utf-8')
    visa_dataset1_encoded = jwt.encode(visa_header, visa_dataset1, visa_key).decode('utf-8')
    visa_dataset2_encoded = jwt.encode(visa_header, visa_dataset2, visa_key).decode('utf-8')
    visa_dataset_gdi_encoded = jwt.encode(visa_header, visa_dataset_gdi, visa_key).decode('utf-8')
    visa_dataset_not_released_encoded = jwt.encode(visa_header, visa_dataset_not_released, visa_key).decode('utf-8')
    return (passport_jwk, visa_jwk, passport_scoped_access_token_encoded, empty_encoded, visa_terms_encoded,
            visa_status_encoded, visa_dataset1_encoded, visa_dataset2_encoded, visa_dataset_gdi_encoded,
            visa_dataset_not_released_encoded)


DATA = generate_token()


async def jwk_response(request):
    """Mock JSON Web Key server, serving both the passport and the visa key."""
    data = {
        "keys": [DATA[0], DATA[1]]
    }
    return web.json_response(data)


async def tokens_response(request):
    """Serve generated tokens."""
    data = [DATA[2], DATA[3], DATA[7]]
    return web.json_response(data)


async def userinfo(request):
    """Mock an authentication to ELIXIR AAI for GA4GH claims."""
    if request.headers.get('Authorization').split(' ')[1] == DATA[3]:
        data = {}
    else:
        data = {
            "ga4gh_passport_v1": [
                DATA[4],
                DATA[5],
                DATA[6],
                DATA[7],
                DATA[8],
                DATA[9]
            ]
        }
    return web.json_response(data)


async def openid_configuration(request):
    """Mock ELIXIR AAI OpenID configuration endpoint."""
    issuer_url = os.getenv('ISSUER_URL', 'http://localhost:8000')
    data = {
        "jwks_uri": f"{issuer_url}/jwk"
    }
    return web.json_response(data)


def init():
    """Start server."""
    app = web.Application()
    app.router.add_get('/openid-configuration', openid_configuration)
    app.router.add_get('/jwk', jwk_response)
    app.router.add_get('/userinfo', userinfo)
    app.router.add_get('/tokens', tokens_response)
    return app


if __name__ == '__main__':
    web.run_app(init(), port=8000)
