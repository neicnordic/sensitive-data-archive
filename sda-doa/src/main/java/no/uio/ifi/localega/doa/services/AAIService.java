package no.uio.ifi.localega.doa.services;

import io.jsonwebtoken.Claims;
import io.jsonwebtoken.JwtException;
import io.jsonwebtoken.security.SignatureException;
import lombok.extern.slf4j.Slf4j;
import no.elixir.clearinghouse.Clearinghouse;
import no.elixir.clearinghouse.model.Visa;
import no.elixir.clearinghouse.model.VisaType;
import org.apache.commons.lang3.StringUtils;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.stereotype.Service;
import org.springframework.util.CollectionUtils;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.GeneralSecurityException;
import java.util.*;
import java.util.stream.Collectors;

/**
 * Service for extracting datasets access information from the JWT token.
 */
@Slf4j
@Service
public class AAIService {

    @Value("${ga4gh.passport.userinfo-endpoint-url}")
    private String userInfoEndpointURL;

    @Value("${ga4gh.passport.openid-configuration-url}")
    private String openIDConfigurationURL;

    @Value("${ga4gh.passport.public-key-path}")
    private String passportPublicKeyPath;

    @Value("${ga4gh.visa.public-key-path}")
    private String visaPublicKeyPath;

    /**
     * Extracts datasets access information from the JWT or opaque access token.
     *
     * @param accessToken JWT or opaque access token.
     * @return IDs of datasets user has access to.
     */
    public Collection<String> getDatasetIds(String accessToken) {
        Collection<Visa> visas = new ArrayList<>();
        if (StringUtils.countMatches(accessToken, '.') == 2) {
            if (isVisaToken(accessToken)) {
                getVisa(accessToken).ifPresent(visas::add);
            } else {
                visas.addAll(getVisasFromPassportScopedAccessToken(accessToken));
            }
        } else { // opaque token
            visas = getVisasFromOpaqueToken(accessToken);
        }

        List<Visa> controlledAccessGrantsVisas = visas
                .stream()
                .filter(v -> v.getType().equalsIgnoreCase(VisaType.ControlledAccessGrants.name()))
                .collect(Collectors.toList());

        if (CollectionUtils.isEmpty(controlledAccessGrantsVisas)) {
            log.info("Unauthorized access attempt: user doesn't have any valid visas.");
        }

        String subject = controlledAccessGrantsVisas.stream().findFirst().orElseThrow(RuntimeException::new).getSub();

        log.info("Authentication and authorization attempt. User {} provided following valid GA4GH Visas: {}", subject, controlledAccessGrantsVisas);
        Set<String> datasets = controlledAccessGrantsVisas
                .stream()
                .map(Visa::getValue)
                .map(d -> StringUtils.stripEnd(d, "/"))
                .map(d -> StringUtils.substringAfterLast(d, "/"))
                .collect(Collectors.toSet());
        log.info("User has access to the following datasets: {}", datasets);
        return datasets;
    }

    protected Collection<Visa> getVisasFromOpaqueToken(String accessToken) {
        return Clearinghouse.INSTANCE.getVisaTokensFromOpaqueToken(accessToken, userInfoEndpointURL)
                .stream()
                .map(this::getVisa)
                .filter(Optional::isPresent)
                .map(Optional::get)
                .collect(Collectors.toList());
    }

    protected Collection<Visa> getVisasFromPassportScopedAccessToken(String passportScopedAccessToken) {
        Collection<String> visaTokens;
        try {
            String passportPublicKey = Files.readString(Path.of(passportPublicKeyPath));
            visaTokens = Clearinghouse.INSTANCE.getVisaTokensWithPEMPublicKey(passportScopedAccessToken, passportPublicKey);
        } catch (IOException e) {
            visaTokens = Clearinghouse.INSTANCE.getVisaTokens(passportScopedAccessToken, openIDConfigurationURL);
        }
        return visaTokens
                .stream()
                .map(this::getVisa)
                .filter(Optional::isPresent)
                .map(Optional::get)
                .collect(Collectors.toList());
    }

    protected Optional<Visa> getVisa(String visaToken) {
        try {
            String visaPublicKey = Files.readString(Path.of(visaPublicKeyPath));
            return Clearinghouse.INSTANCE.getVisaWithPEMPublicKey(visaToken, visaPublicKey);
        } catch (IOException e) {
            return Clearinghouse.INSTANCE.getVisa(visaToken);
        }
    }

    /**
     * Verifies a JWT's signature and returns the verified subject ({@code sub} claim). Tries the
     * visa public key first (the common case: the token is a visa, and the key is configured),
     * falling back to the passport public key / OpenID configuration's JWKS endpoint.
     *
     * @param accessToken JWT to verify.
     * @return the verified subject.
     * @throws JwtException if the signature doesn't verify against either key source.
     */
    public String verifySignatureAndGetSubject(String accessToken) {
        return getClaimsIfVisaKeyMatches(accessToken)
                .orElseGet(() -> getPassportClaims(accessToken))
                .getSubject();
    }

    /**
     * Decides whether {@code accessToken} is itself a visa, by checking whether its signature
     * verifies against the configured visa public key and it carries a {@code ga4gh_visa_v1}
     * claim. If no visa public key is configured, or the signature doesn't match it, the token is
     * treated as a passport-scoped access token instead: unlike the passport key, the visa key has
     * no OIDC fallback configured, so there's no way to verify against it when it's absent.
     *
     * @param accessToken JWT or opaque access token.
     * @return {@code true} if the token verifies as a visa against the configured visa public key.
     */
    private boolean isVisaToken(String accessToken) {
        return getClaimsIfVisaKeyMatches(accessToken)
                .map(claims -> claims.containsKey("ga4gh_visa_v1"))
                .orElse(false);
    }

    /**
     * Verifies a JWT's signature against the configured visa public key.
     *
     * @param accessToken JWT to verify.
     * @return the verified claims, or empty if no visa public key is configured or the signature
     *     doesn't match it.
     */
    private Optional<Claims> getClaimsIfVisaKeyMatches(String accessToken) {
        if (!Files.isReadable(Path.of(visaPublicKeyPath))) {
            return Optional.empty();
        }
        try {
            String visaPublicKey = Files.readString(Path.of(visaPublicKeyPath));
            return Optional.of(Clearinghouse.INSTANCE.verifyAndGetClaimsWithPEMPublicKey(accessToken, visaPublicKey));
        } catch (SignatureException e) {
            log.debug("Token did not verify against the configured visa public key, trying it as a passport-scoped access token instead", e);
            return Optional.empty();
        } catch (IOException | GeneralSecurityException e) {
            return Optional.empty();
        }
    }

    /**
     * Verifies a JWT's signature against the configured passport public key, falling back to a key
     * resolved from the OpenID configuration's JWKS endpoint only when no local key is configured.
     * Unlike the visa key check, a configured key that doesn't match is a genuine signature failure
     * and is left to propagate rather than silently falling back.
     *
     * @param accessToken JWT to verify.
     * @return the verified claims.
     * @throws JwtException if the signature doesn't verify against either key source.
     */
    private Claims getPassportClaims(String accessToken) {
        try {
            if (Files.isReadable(Path.of(passportPublicKeyPath))) {
                String passportPublicKey = Files.readString(Path.of(passportPublicKeyPath));
                return Clearinghouse.INSTANCE.verifyAndGetClaimsWithPEMPublicKey(accessToken, passportPublicKey);
            }
        } catch (IOException | GeneralSecurityException e) {
            throw new JwtException("Could not verify token against the configured passport public key", e);
        }
        return Clearinghouse.INSTANCE.verifyAndGetClaimsWithOidcUrl(accessToken, openIDConfigurationURL);
    }

}
