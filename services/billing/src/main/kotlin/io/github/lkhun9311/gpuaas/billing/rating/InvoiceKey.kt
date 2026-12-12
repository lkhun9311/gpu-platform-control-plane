package io.github.lkhun9311.gpuaas.billing.rating

import java.time.Instant

/** A tenant's closed window [from, to): the key of an invoice, and with an entry id, of each of its lines. */
data class InvoiceKey(val tenant: String, val from: Instant, val to: Instant) {
    init {
        require(tenant.isNotBlank()) { "tenant is blank" }
        require(from.isBefore(to)) { "window from $from is not before to $to" }
    }
}
