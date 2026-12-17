package no.uio.ifi.localega.doa.services;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import io.jsonwebtoken.JwtException;
import io.jsonwebtoken.Jwts;
import io.jsonwebtoken.security.Jwks;
import io.jsonwebtoken.security.SignatureException;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.springframework.test.util.ReflectionTestUtils;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.PublicKey;
import java.security.interfaces.RSAPublicKey;
import java.time.Instant;
import java.util.Collection;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

/**
 * Covers {@link AAIService}'s use of the two "verify and get claims" Clearinghouse APIs: the
 * default scenario is a token that is itself a visa, signed by the configured visa public key.
 * Also covers the fallbacks (no visa key configured, passport key via PEM or OIDC) and that a
 * token signed by neither key is rejected rather than silently treated as "no access".
 */
class AAIServiceTest {

    private static final String DATASET_URL = "https://example.org/datasets/EGAD00001000001";
    private static final String DATASET_ID = "EGAD00001000001";

    @Test
    void getDatasetIds_returnsDatasetIds_whenTokenIsAVisaSignedByTheVisaKey(@TempDir Path tempDir) throws Exception {
        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        String token = visaToken("legit-user@example.org", visaKeyPair);

        AAIService aaiService = new AAIService();
        ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
        ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", tempDir.resolve("missing-passport.pem").toString());

        Collection<String> datasetIds = aaiService.getDatasetIds(token);

        assertEquals(1, datasetIds.size());
        assertTrue(datasetIds.contains(DATASET_ID));
    }

    @Test
    void verifySignatureAndGetSubject_returnsSubject_whenTokenIsAVisaSignedByTheVisaKey(@TempDir Path tempDir) throws Exception {
        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        String token = visaToken("legit-user@example.org", visaKeyPair);

        AAIService aaiService = new AAIService();
        ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
        ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", tempDir.resolve("missing-passport.pem").toString());

        assertEquals("legit-user@example.org", aaiService.verifySignatureAndGetSubject(token));
    }

    @Test
    void getDatasetIds_verifiesTheVisaLocally_withoutCallingAnyNetworkEndpoint(@TempDir Path tempDir) throws Exception {
        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        // Every URL the service could call over the network is poisoned: if it fell through to
        // any API call instead of verifying locally against the visa public key, the connection
        // would fail and the test would fail with it, instead of silently passing anyway.
        String unreachableUrl = "http://127.0.0.1:1/unreachable";
        String token = Jwts.builder()
                .subject("legit-user@example.org")
                .issuer(unreachableUrl + "/")
                .header().add("jku", unreachableUrl).and()
                .claim("ga4gh_visa_v1", Map.of(
                        "type", "ControlledAccessGrants",
                        "asserted", Instant.now().getEpochSecond(),
                        "value", DATASET_URL,
                        "source", "https://ga4gh.org/duri/no_org2"))
                .signWith(visaKeyPair.getPrivate())
                .compact();

        AAIService aaiService = new AAIService();
        ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
        ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", tempDir.resolve("missing-passport.pem").toString());
        ReflectionTestUtils.setField(aaiService, "openIDConfigurationURL", unreachableUrl);
        ReflectionTestUtils.setField(aaiService, "userInfoEndpointURL", unreachableUrl);

        Collection<String> datasetIds = aaiService.getDatasetIds(token);

        assertEquals(1, datasetIds.size());
        assertTrue(datasetIds.contains(DATASET_ID));
    }

    @Test
    void getDatasetIds_verifiesThePassportLocally_withoutCallingTheOidcEndpoint(@TempDir Path tempDir) throws Exception {
        KeyPair passportKeyPair = generateRsaKeyPair();
        Path passportPublicKeyPath = tempDir.resolve("passport-public-key.pem");
        Files.writeString(passportPublicKeyPath, toPem(passportKeyPair.getPublic()));

        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        // The passport-scoped flow legitimately has to call "/userinfo" to fetch the visas (the
        // access token doesn't carry them itself), so that part is a real local server rather
        // than poisoned. What must NOT happen is a call to the OIDC endpoint below, since a
        // matching passport public key is configured.
        HttpServer server = HttpServer.create(new InetSocketAddress("localhost", 0), 0);
        try {
            int port = server.getAddress().getPort();
            String embeddedVisaToken = visaToken("legit-user@example.org", visaKeyPair);
            server.createContext("/userinfo", exchange ->
                    respondJson(exchange, "{\"ga4gh_passport_v1\":[\"" + embeddedVisaToken + "\"]}"));
            server.start();

            String passportScopedToken = Jwts.builder()
                    .subject("legit-user@example.org")
                    .issuer("http://localhost:" + port + "/")
                    .signWith(passportKeyPair.getPrivate())
                    .compact();

            AAIService aaiService = new AAIService();
            ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
            ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", passportPublicKeyPath.toString());
            // Poisoned: the passport key is present and matches, so this must never be touched;
            // if it were, the connection would fail and the test would fail along with it.
            ReflectionTestUtils.setField(aaiService, "openIDConfigurationURL", "http://127.0.0.1:1/unreachable");

            Collection<String> datasetIds = aaiService.getDatasetIds(passportScopedToken);

            assertEquals(1, datasetIds.size());
            assertTrue(datasetIds.contains(DATASET_ID));
        } finally {
            server.stop(0);
        }
    }

    @Test
    void verifySignatureAndGetSubject_fallsBackToThePassportKey_whenNoVisaPublicKeyIsConfigured(@TempDir Path tempDir) throws Exception {
        KeyPair passportKeyPair = generateRsaKeyPair();
        Path passportPublicKeyPath = tempDir.resolve("passport-public-key.pem");
        Files.writeString(passportPublicKeyPath, toPem(passportKeyPair.getPublic()));

        String token = Jwts.builder()
                .subject("legit-user@example.org")
                .signWith(passportKeyPair.getPrivate())
                .compact();

        AAIService aaiService = new AAIService();
        ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", tempDir.resolve("missing-visa.pem").toString());
        ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", passportPublicKeyPath.toString());

        assertEquals("legit-user@example.org", aaiService.verifySignatureAndGetSubject(token));
    }

    @Test
    void verifySignatureAndGetSubject_returnsSubject_whenResolvedFromTheOidcJWKS(@TempDir Path tempDir) throws Exception {
        KeyPair keyPair = generateRsaKeyPair();
        String jwkJson = Jwks.json(Jwks.builder().key((RSAPublicKey) keyPair.getPublic()).id("kid1").build());

        HttpServer server = HttpServer.create(new InetSocketAddress("localhost", 0), 0);
        try {
            int port = server.getAddress().getPort();
            server.createContext("/openid-configuration", exchange ->
                    respondJson(exchange, "{\"jwks_uri\":\"http://localhost:" + port + "/jwks\"}"));
            server.createContext("/jwks", exchange -> respondJson(exchange, "{\"keys\":[" + jwkJson + "]}"));
            server.start();

            String token = Jwts.builder()
                    .header().add("kid", "kid1").and()
                    .subject("legit-user@example.org")
                    .signWith(keyPair.getPrivate())
                    .compact();

            AAIService aaiService = new AAIService();
            ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", tempDir.resolve("missing-visa.pem").toString());
            ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", tempDir.resolve("missing-passport.pem").toString());
            ReflectionTestUtils.setField(aaiService, "openIDConfigurationURL", "http://localhost:" + port + "/openid-configuration");

            assertEquals("legit-user@example.org", aaiService.verifySignatureAndGetSubject(token));
        } finally {
            server.stop(0);
        }
    }

    @Test
    void getDatasetIds_resolvesDatasetsViaOidcFallback_whenNoPassportPublicKeyIsConfigured(@TempDir Path tempDir) throws Exception {
        // Distinct from verifySignatureAndGetSubject_returnsSubject_whenResolvedFromTheOidcJWKS
        // above: that one covers getPassportClaims()'s own OIDC fallback
        // (verifyAndGetClaimsWithOidcUrl), used only by verifySignatureAndGetSubject().
        // getDatasetIds() instead goes through getVisasFromPassportScopedAccessToken(), which has
        // its own, separate OIDC fallback (Clearinghouse.getVisaTokens()) for actually fetching
        // and resolving the visas, not just verifying the access token's signature.
        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        KeyPair oidcKeyPair = generateRsaKeyPair();
        String jwkJson = Jwks.json(Jwks.builder().key((RSAPublicKey) oidcKeyPair.getPublic()).id("kid1").build());

        HttpServer server = HttpServer.create(new InetSocketAddress("localhost", 0), 0);
        try {
            int port = server.getAddress().getPort();
            String embeddedVisaToken = visaToken("legit-user@example.org", visaKeyPair);
            server.createContext("/openid-configuration", exchange ->
                    respondJson(exchange, "{\"jwks_uri\":\"http://localhost:" + port + "/jwks\"}"));
            server.createContext("/jwks", exchange -> respondJson(exchange, "{\"keys\":[" + jwkJson + "]}"));
            server.createContext("/userinfo", exchange ->
                    respondJson(exchange, "{\"ga4gh_passport_v1\":[\"" + embeddedVisaToken + "\"]}"));
            server.start();

            String passportScopedToken = Jwts.builder()
                    .header().add("kid", "kid1").and()
                    .subject("legit-user@example.org")
                    .issuer("http://localhost:" + port + "/")
                    .signWith(oidcKeyPair.getPrivate())
                    .compact();

            AAIService aaiService = new AAIService();
            ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
            // Missing, so getVisasFromPassportScopedAccessToken() must fall back to resolving the
            // visas via the OIDC configuration above instead of a local PEM key.
            ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", tempDir.resolve("missing-passport.pem").toString());
            ReflectionTestUtils.setField(aaiService, "openIDConfigurationURL", "http://localhost:" + port + "/openid-configuration");

            Collection<String> datasetIds = aaiService.getDatasetIds(passportScopedToken);

            assertEquals(1, datasetIds.size());
            assertTrue(datasetIds.contains(DATASET_ID));
        } finally {
            server.stop(0);
        }
    }

    @Test
    void verifySignatureAndGetSubject_throws_whenSignedByNeitherConfiguredKey(@TempDir Path tempDir) throws Exception {
        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        KeyPair passportKeyPair = generateRsaKeyPair();
        Path passportPublicKeyPath = tempDir.resolve("passport-public-key.pem");
        Files.writeString(passportPublicKeyPath, toPem(passportKeyPair.getPublic()));

        KeyPair attackerKeyPair = generateRsaKeyPair();
        String forgedToken = Jwts.builder()
                .subject("attacker@example.org")
                .signWith(attackerKeyPair.getPrivate())
                .compact();

        AAIService aaiService = new AAIService();
        ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
        ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", passportPublicKeyPath.toString());

        assertThrows(JwtException.class, () -> aaiService.verifySignatureAndGetSubject(forgedToken),
                "A token signed by neither the visa nor the passport key must be rejected");
    }

    @Test
    void getDatasetIds_throws_whenTheTokenIsForged_insteadOfReturningNoAccess(@TempDir Path tempDir) throws Exception {
        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        KeyPair passportKeyPair = generateRsaKeyPair();
        Path passportPublicKeyPath = tempDir.resolve("passport-public-key.pem");
        Files.writeString(passportPublicKeyPath, toPem(passportKeyPair.getPublic()));

        KeyPair attackerKeyPair = generateRsaKeyPair();
        String forgedToken = visaToken("attacker@example.org", attackerKeyPair);

        AAIService aaiService = new AAIService();
        ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
        ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", passportPublicKeyPath.toString());

        // Not signed by the visa key, so isVisaToken() is false and this falls through to the
        // passport path, where Clearinghouse.getVisaTokensWithPEMPublicKey() rejects the forged
        // signature by throwing SignatureException directly - it never reaches getDatasetIds()'s
        // own orElseThrow(RuntimeException::new), which only fires for a validly signed token
        // with no ControlledAccessGrants visa (see
        // getDatasetIds_throws_whenAValidTokenCarriesNoControlledAccessGrantsVisa below). Either
        // way, it must fail loudly, not be quietly treated as "authenticated user with zero
        // dataset access".
        assertThrows(SignatureException.class, () -> aaiService.getDatasetIds(forgedToken),
                "A forged token must raise an exception, not resolve to an empty dataset list");
    }

    @Test
    void getDatasetIds_throws_whenAValidTokenCarriesNoControlledAccessGrantsVisa(@TempDir Path tempDir) throws Exception {
        KeyPair visaKeyPair = generateRsaKeyPair();
        Path visaPublicKeyPath = tempDir.resolve("visa-public-key.pem");
        Files.writeString(visaPublicKeyPath, toPem(visaKeyPair.getPublic()));

        // Genuinely signed by the configured visa key, so it passes verification - but it only
        // carries a non-ControlledAccessGrants visa (the specific type doesn't matter, as long as
        // it isn't "ControlledAccessGrants"), so getDatasetIds() must still refuse access rather
        // than silently resolving to zero datasets.
        String token = Jwts.builder()
                .subject("legit-user@example.org")
                .claim("ga4gh_visa_v1", Map.of(
                        "type", "AcceptedTermsAndPolicies",
                        "asserted", Instant.now().getEpochSecond(),
                        "value", DATASET_URL,
                        "source", "https://ga4gh.org/duri/no_org2"))
                .signWith(visaKeyPair.getPrivate())
                .compact();

        AAIService aaiService = new AAIService();
        ReflectionTestUtils.setField(aaiService, "visaPublicKeyPath", visaPublicKeyPath.toString());
        ReflectionTestUtils.setField(aaiService, "passportPublicKeyPath", tempDir.resolve("missing-passport.pem").toString());

        RuntimeException exception = assertThrows(RuntimeException.class, () -> aaiService.getDatasetIds(token),
                "A verified token with no ControlledAccessGrants visa must raise an exception, not resolve to an empty dataset list");
        assertEquals(RuntimeException.class, exception.getClass(),
                "Must be getDatasetIds()'s own orElseThrow(RuntimeException::new), not a signature failure");
    }

    private static String visaToken(String subject, KeyPair signingKeyPair) {
        return Jwts.builder()
                .subject(subject)
                .claim("ga4gh_visa_v1", Map.of(
                        "type", "ControlledAccessGrants",
                        "asserted", Instant.now().getEpochSecond(),
                        "value", DATASET_URL,
                        "source", "https://ga4gh.org/duri/no_org2"))
                .signWith(signingKeyPair.getPrivate())
                .compact();
    }

    private static void respondJson(HttpExchange exchange, String body) throws IOException {
        byte[] bytes = body.getBytes(StandardCharsets.UTF_8);
        exchange.getResponseHeaders().add("Content-Type", "application/json");
        exchange.sendResponseHeaders(200, bytes.length);
        exchange.getResponseBody().write(bytes);
        exchange.close();
    }

    private static KeyPair generateRsaKeyPair() throws Exception {
        KeyPairGenerator generator = KeyPairGenerator.getInstance("RSA");
        generator.initialize(2048);
        return generator.generateKeyPair();
    }

    private static String toPem(PublicKey publicKey) {
        String encoded = java.util.Base64.getEncoder().encodeToString(publicKey.getEncoded());
        StringBuilder pem = new StringBuilder("-----BEGIN PUBLIC KEY-----\n");
        for (int i = 0; i < encoded.length(); i += 64) {
            pem.append(encoded, i, Math.min(i + 64, encoded.length())).append("\n");
        }
        pem.append("-----END PUBLIC KEY-----\n");
        return pem.toString();
    }
}
