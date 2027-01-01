package io.github.lkhun9311.gpuaas.billing.web

import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.config.Role
import org.springframework.boot.autoconfigure.condition.ConditionalOnWebApplication
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Configuration
import org.springframework.http.HttpStatus
import org.springframework.security.config.annotation.web.builders.HttpSecurity
import org.springframework.security.config.http.SessionCreationPolicy
import org.springframework.security.core.Authentication
import org.springframework.security.core.GrantedAuthority
import org.springframework.security.core.authority.SimpleGrantedAuthority
import org.springframework.security.core.userdetails.UserDetails
import org.springframework.security.core.userdetails.UserDetailsService
import org.springframework.security.core.userdetails.UsernameNotFoundException
import org.springframework.security.crypto.factory.PasswordEncoderFactories
import org.springframework.security.crypto.password.PasswordEncoder
import org.springframework.security.web.SecurityFilterChain
import org.springframework.security.web.authentication.HttpStatusEntryPoint
import org.springframework.stereotype.Component

/** An authenticated account: a role, and for anyone but an admin, the one tenant it may read. */
class Caller(private val name: String, private val pw: String, val role: Role, val tenant: String?) : UserDetails {
    override fun getUsername() = name

    override fun getPassword() = pw

    override fun getAuthorities(): Collection<GrantedAuthority> = listOf(SimpleGrantedAuthority("ROLE_${role.name}"))
}

/**
 * The control API's read rule, applied to invoices: an admin reads every tenant, anyone else only its own.
 * Another tenant's invoice is refused, not answered empty, so the answer's shape does not tell absent from forbidden.
 */
@Component
class Access {
    fun canRead(auth: Authentication?, tenant: String): Boolean {
        val c = auth?.principal as? Caller ?: return false
        return c.role == Role.ADMIN || c.tenant == tenant
    }

    /** Whether a decision is told with its origin and reason, which are the administrator's records of it. */
    fun readsAsThePlatform(auth: Authentication?): Boolean = (auth?.principal as? Caller)?.role == Role.ADMIN
}

/**
 * HTTP Basic over a fixed account list, as the control API does it, so one operator credential scheme covers both.
 * Only in a web application: the CronJob's run has no HTTP port.
 */
@Configuration
@ConditionalOnWebApplication
class SecurityConfig {

    @Bean
    fun api(http: HttpSecurity): SecurityFilterChain {
        http.csrf { it.disable() }
            .sessionManagement { it.sessionCreationPolicy(SessionCreationPolicy.STATELESS) }
            .authorizeHttpRequests { it.requestMatchers("/actuator/health/**").permitAll().anyRequest().authenticated() }
            // No Basic challenge, so a browser never prompts for or caches these credentials.
            .httpBasic { it.authenticationEntryPoint(HttpStatusEntryPoint(HttpStatus.UNAUTHORIZED)) }
            .exceptionHandling { it.authenticationEntryPoint(HttpStatusEntryPoint(HttpStatus.UNAUTHORIZED)) }
        return http.build()
    }

    @Bean
    fun passwordEncoder(): PasswordEncoder = PasswordEncoderFactories.createDelegatingPasswordEncoder()

    /** Refuses at startup an account that would read no tenant, or an admin bound to one. */
    @Bean
    fun users(props: BillingProperties): UserDetailsService {
        val byName = HashMap<String, Caller>()
        for (u in props.users) {
            val bound = !u.tenant.isNullOrBlank()
            check(u.role == Role.ADMIN || bound) { "user ${u.name} is ${u.role} and names no tenant" }
            check(u.role != Role.ADMIN || !bound) { "user ${u.name} is an admin and names a tenant; admins read all" }
            check(byName.put(u.name, Caller(u.name, u.password, u.role, u.tenant?.takeIf { bound })) == null) {
                "user ${u.name} is listed twice"
            }
        }
        return UserDetailsService { name -> byName[name] ?: throw UsernameNotFoundException("unknown user") }
    }
}
