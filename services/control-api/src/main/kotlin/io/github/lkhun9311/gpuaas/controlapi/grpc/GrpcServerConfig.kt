package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.key.grpc.KeyGrpcService
import io.github.lkhun9311.gpuaas.controlapi.key.port.ResolveKeyUseCase
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseReconciler
import io.github.lkhun9311.gpuaas.controlapi.release.gateway.GatewayServedModels
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.ModelReleaseGrpcService
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedModels
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedRevisionUseCase
import io.github.lkhun9311.gpuaas.controlapi.security.Access
import io.github.lkhun9311.gpuaas.controlapi.security.TokenCallers
import io.github.lkhun9311.gpuaas.controlapi.usage.grpc.UsageGrpcService
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery
import io.grpc.BindableService
import io.grpc.Server
import io.grpc.ServerBuilder
import io.grpc.ServerInterceptors
import io.grpc.netty.shaded.io.grpc.netty.NettyServerBuilder
import java.time.Duration
import java.util.concurrent.TimeUnit
import org.slf4j.LoggerFactory
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.context.SmartLifecycle
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Configuration
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.security.authentication.dao.DaoAuthenticationProvider
import org.springframework.security.core.userdetails.UserDetailsService
import org.springframework.security.crypto.password.PasswordEncoder
import org.springframework.transaction.PlatformTransactionManager
import org.springframework.transaction.TransactionDefinition
import org.springframework.transaction.support.TransactionTemplate

/** A service with work left over from calls it has already answered. */
interface DrainsOnStop {

    /** Returns when that work is done, or after [atMost]. */
    fun drain(atMost: Duration)
}

/**
 * The services and the interceptor every gRPC server here carries, production's and the tests' alike.
 * Building both from this one place is what lets an in-process test speak for the real port.
 */
class GrpcServices(
    val services: List<BindableService>,
    val auth: CallAuthInterceptor,
) {
    fun <T : ServerBuilder<T>> bindTo(builder: ServerBuilder<T>): ServerBuilder<T> {
        services.forEach { builder.addService(ServerInterceptors.intercept(it, auth)) }
        return builder
    }
}

@Configuration(proxyBeanMethods = false)
class GrpcServerConfig {

    /**
     * The port's one way in: signed tokens, and the REST accounts' passwords only when the development setting asks.
     * The password check is the one the REST filter chain makes, built over the same accounts and encoder.
     */
    @Bean
    fun callAuth(
        props: GrpcProperties,
        tokens: TokenCallers,
        users: UserDetailsService,
        encoder: PasswordEncoder,
    ): CallAuthInterceptor {
        val log = LoggerFactory.getLogger(CallAuthInterceptor::class.java)
        if (props.basicAuth) {
            log.warn("the gRPC port accepts passwords (control-api.grpc.basic-auth), which is for local development")
        } else if (props.enabled && !tokens.configured()) {
            log.warn("no token issuer is configured (control-api.tokens.issuers), so every gRPC call is refused")
        }
        // The provider is not a bean, because an AuthenticationProvider bean would change how Spring Security builds
        // the REST port's authentication manager.
        val basic = if (props.basicAuth) DaoAuthenticationProvider(users).apply { setPasswordEncoder(encoder) } else null
        return CallAuthInterceptor(tokens, basic)
    }

    @Bean
    fun domainCalls(tx: PlatformTransactionManager, jdbc: JdbcClient, props: GrpcProperties): DomainCalls =
        DomainCalls(domainCallTemplate(tx), jdbc, props.maxCallDuration)

    /**
     * The transaction every call on the gRPC port runs in.
     *
     * A use case that asks for an isolation level of its own joins this transaction, and a joined transaction keeps
     * the level it was opened with.
     * So the level is set here: one snapshot for the whole call, which is what the usage answer needs to read its
     * sources, their marks and the rows together.
     * The calls only read, so the snapshot costs them no serialization failure.
     */
    internal fun domainCallTemplate(tx: PlatformTransactionManager): TransactionTemplate =
        TransactionTemplate(tx).apply {
            isReadOnly = true
            isolationLevel = TransactionDefinition.ISOLATION_REPEATABLE_READ
        }

    @Bean
    fun servedModels(props: GrpcProperties): ServedModels {
        if (props.releaseGatewayUrl.startsWith("http://")) {
            LoggerFactory.getLogger(GatewayServedModels::class.java).warn(
                "tenant keys go to the gateway in plaintext (control-api.grpc.release-gateway-url is http://); " +
                    "use https:// where others can read that network",
            )
        }
        return GatewayServedModels(props.releaseGatewayUrl)
    }

    @Bean
    fun grpcServices(
        resolving: ResolveKeyUseCase,
        usage: TenantUsageQuery,
        releases: ModelReleaseUseCase,
        served: ServedRevisionUseCase,
        journal: ReleaseJournal,
        access: Access,
        auth: CallAuthInterceptor,
        calls: DomainCalls,
        props: GrpcProperties,
    ): GrpcServices {
        return GrpcServices(
            listOfNotNull(
                KeyGrpcService(resolving, calls),
                UsageGrpcService(usage, access, calls, props.maxStreamDuration),
                // Without its RBAC every release call would fail as a Kubernetes 403, so the service is not served at
                // all unless the deployment that grants it turns it on.
                if (props.releasesEnabled) {
                    ModelReleaseGrpcService(
                        releases,
                        served,
                        journal,
                        ClusterCalls(props.maxCallDuration),
                        props.maxStreamDuration,
                        props.rolloutPollInterval,
                        props.servedCheckInterval,
                    )
                } else {
                    null
                },
            ),
            auth,
        )
    }

    /** Reads InferenceDeployments, so it runs only where the release service has its RBAC. */
    @Bean
    @ConditionalOnProperty(prefix = "control-api.grpc", name = ["releases-enabled"], havingValue = "true")
    fun releaseReconciler(deployments: InferenceDeployments, journal: ReleaseJournal, props: GrpcProperties) =
        ReleaseReconcilerLifecycle(
            ReleaseReconciler(deployments, journal, props.releaseSettleAfter),
            props.releaseReconcileInterval,
        )

    @Bean
    @ConditionalOnProperty(prefix = "control-api.grpc", name = ["enabled"], havingValue = "true", matchIfMissing = true)
    fun grpcServer(services: GrpcServices, props: GrpcProperties): GrpcServerLifecycle =
        GrpcServerLifecycle(services, props)
}

/** Runs the gRPC port for as long as the Spring context runs, beside the REST port and not instead of it. */
class GrpcServerLifecycle(private val services: GrpcServices, private val props: GrpcProperties) : SmartLifecycle {

    private val log = LoggerFactory.getLogger(GrpcServerLifecycle::class.java)

    @Volatile
    private var server: Server? = null

    private var transport: GrpcTransport? = null

    /** The bound port, which differs from the configured one when that was 0. */
    val port: Int
        get() = server?.port ?: -1

    override fun start() {
        val t = GrpcTransport.open(props)
        val s = try {
            services.bindTo(NettyServerBuilder.forAddress(t.address, t.credentials)).build().start()
        } catch (e: Exception) {
            t.close()
            throw e
        }
        transport = t
        server = s
        if (props.plaintext) {
            log.warn("gRPC listening on loopback port {} in plaintext, for local development", s.port)
        } else {
            log.info("gRPC listening on port {} with TLS", s.port)
        }
    }

    /**
     * Lets calls in flight finish for as long as a unary call may take, then cuts what is left.
     * A stream may run longer than that, so shutdown can end one early; its reader resumes from the last row it kept.
     */
    override fun stop() {
        val s = server ?: return
        s.shutdown()
        if (!s.awaitTermination(props.maxCallDuration.toMillis(), TimeUnit.MILLISECONDS)) {
            s.shutdownNow()
        }
        // Spring closes the database after this, so what an answered call still has to write is waited for here.
        services.services.filterIsInstance<DrainsOnStop>().forEach { it.drain(props.maxCallDuration) }
        transport?.close()
        transport = null
        server = null
    }

    override fun isRunning(): Boolean = server != null
}
