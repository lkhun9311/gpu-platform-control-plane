package io.github.lkhun9311.gpuaas.controlapi.security;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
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
import org.springframework.security.web.authentication.www.BasicAuthenticationFilter;

/**
 * A person's sign-in token ({@link PersonTokenFilter}) or HTTP Basic over a fixed account list, with roles enforced per
 * method by {@link Access}.
 *
 * <p>Basic keeps the service self-contained for a kind cluster.
 * The gRPC port authenticates by signed tokens too ({@link TokenCallers}), and the two share every decision, because
 * those are made on the {@link Caller} and not on how it was authenticated.
 */
@Configuration
@EnableMethodSecurity
public class SecurityConfig {

    @Bean
    SecurityFilterChain api(HttpSecurity http, TokenCallers tokens) throws Exception {
        http.csrf(c -> c.disable())
                .sessionManagement(s -> s.sessionCreationPolicy(SessionCreationPolicy.STATELESS))
                .authorizeHttpRequests(a -> a.requestMatchers("/actuator/health/**", "/v3/api-docs", "/v3/api-docs/**")
                        .permitAll()
                        .anyRequest()
                        .authenticated())
                .addFilterBefore(new PersonTokenFilter(tokens), BasicAuthenticationFilter.class)
                // A refusal carries no Basic challenge, so a browser never prompts for or caches these credentials.
                // CSRF protection is off because the API is stateless, and an uncached credential is what leaves a
                // forged cross-site request nothing to ride on.
                // A bearer token is never sent by a browser on its own either; the console's server adds it.
                .httpBasic(b -> b.authenticationEntryPoint(new HttpStatusEntryPoint(HttpStatus.UNAUTHORIZED)))
                .exceptionHandling(e -> e.authenticationEntryPoint(new HttpStatusEntryPoint(HttpStatus.UNAUTHORIZED)));
        return http.build();
    }

    @Bean
    PasswordEncoder passwordEncoder() {
        return PasswordEncoderFactories.createDelegatingPasswordEncoder();
    }

    /** Refuses at startup an account list that {@link Caller#bound} does not accept, or that gives one name to two callers. */
    @Bean
    UserDetailsService users(ControlApiProperties props, TokenCallers tokens) {
        Map<String, Caller> byName = new HashMap<>();
        for (ControlApiProperties.User u : props.users()) {
            // The audit log and the memory of an operation know a caller by its name alone.
            if (tokens.names(u.name())) {
                throw new IllegalStateException("a user in control-api.users has the name of a token caller");
            }
            if (byName.put(u.name(), Caller.bound("user " + u.name(), u.name(), u.password(), u.role(), u.tenant())) != null) {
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
