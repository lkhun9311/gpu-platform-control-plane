package io.github.lkhun9311.gpuaas.controlapi.security;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import java.util.HashMap;
import java.util.Map;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.http.HttpStatus;
import org.springframework.security.config.annotation.method.configuration.EnableMethodSecurity;
import org.springframework.security.config.annotation.web.builders.HttpSecurity;
import org.springframework.security.config.http.SessionCreationPolicy;
import org.springframework.security.core.userdetails.UserDetailsService;
import org.springframework.security.core.userdetails.UsernameNotFoundException;
import org.springframework.security.crypto.factory.PasswordEncoderFactories;
import org.springframework.security.crypto.password.PasswordEncoder;
import org.springframework.security.web.SecurityFilterChain;
import org.springframework.security.web.authentication.HttpStatusEntryPoint;

/**
 * HTTP Basic over a fixed account list, with roles enforced per method by {@link Access}.
 *
 * <p>Basic keeps the service self-contained for a kind cluster; an OIDC resource server would replace only the user
 * lookup, because every decision is made on the {@link Caller} and not on how it was authenticated.
 */
@Configuration
@EnableMethodSecurity
public class SecurityConfig {

    @Bean
    SecurityFilterChain api(HttpSecurity http) throws Exception {
        http.csrf(c -> c.disable())
                .sessionManagement(s -> s.sessionCreationPolicy(SessionCreationPolicy.STATELESS))
                .authorizeHttpRequests(a -> a.requestMatchers("/actuator/health/**", "/v3/api-docs", "/v3/api-docs/**")
                        .permitAll()
                        .anyRequest()
                        .authenticated())
                // A refusal carries no Basic challenge, so a browser never prompts for or caches these credentials.
                // CSRF protection is off because the API is stateless, and an uncached credential is what leaves a
                // forged cross-site request nothing to ride on.
                .httpBasic(b -> b.authenticationEntryPoint(new HttpStatusEntryPoint(HttpStatus.UNAUTHORIZED)))
                .exceptionHandling(e -> e.authenticationEntryPoint(new HttpStatusEntryPoint(HttpStatus.UNAUTHORIZED)));
        return http.build();
    }

    @Bean
    PasswordEncoder passwordEncoder() {
        return PasswordEncoderFactories.createDelegatingPasswordEncoder();
    }

    /**
     * Refuses at startup an account list that would let a tenant-bound role act on no tenant, or on every one.
     * An admin and a usage-reader act across tenants, so a tenant named for either is refused rather than ignored.
     */
    @Bean
    UserDetailsService users(ControlApiProperties props) {
        Map<String, Caller> byName = new HashMap<>();
        for (ControlApiProperties.User u : props.users()) {
            boolean bound = u.tenant() != null && !u.tenant().isBlank();
            boolean acrossTenants = u.role() == Role.ADMIN || u.role() == Role.USAGE_READER;
            if (!acrossTenants && !bound) {
                throw new IllegalStateException("user " + u.name() + " is " + u.role() + " and names no tenant");
            }
            if (acrossTenants && bound) {
                throw new IllegalStateException(
                        "user " + u.name() + " is " + u.role() + " and names a tenant; that role reads every tenant");
            }
            if (byName.put(u.name(), new Caller(u.name(), u.password(), u.role(), bound ? u.tenant() : null)) != null) {
                throw new IllegalStateException("user " + u.name() + " is listed twice");
            }
        }
        return name -> {
            Caller c = byName.get(name);
            if (c == null) {
                throw new UsernameNotFoundException("unknown user");
            }
            return c;
        };
    }
}
