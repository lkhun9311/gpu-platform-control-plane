package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.rating.GpuMeterPage
import io.github.lkhun9311.gpuaas.billing.rating.GpuMeterSource
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicInteger
import org.springframework.boot.test.context.TestConfiguration
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Primary

/**
 * The GPU meter as billing sees it, answering from pages a test sets per tenant.
 * It is not configured for a tenant no test gave a page, so every test written before GPU time was rated runs as it
 * did: without a meter.
 */
class FakeGpuMeter : GpuMeterSource {
    private val pages = ConcurrentHashMap<String, (InvoiceKey) -> GpuMeterPage>()

    val reads = AtomicInteger()

    /** A meter is configured in a test as soon as one tenant has a page, and for every tenant then. */
    override val configured: Boolean get() = pages.isNotEmpty()

    fun set(tenant: String, page: (InvoiceKey) -> GpuMeterPage) {
        pages[tenant] = page
    }

    fun reset() {
        pages.clear()
        reads.set(0)
    }

    override fun read(key: InvoiceKey): GpuMeterPage {
        reads.incrementAndGet()
        return (pages[key.tenant] ?: error("the fake GPU meter has no page for ${key.tenant}"))(key)
    }
}

@TestConfiguration(proxyBeanMethods = false)
class FakeGpuMeterConfig {
    @Bean
    @Primary
    fun fakeGpuMeter() = FakeGpuMeter()
}
