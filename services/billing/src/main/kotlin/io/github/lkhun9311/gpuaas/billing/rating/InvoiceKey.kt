package io.github.lkhun9311.gpuaas.billing.rating

import java.time.Instant

/** A tenant's closed window [from, to): the key of an invoice, and with an entry id, of each of its lines. */
data class InvoiceKey(val tenant: String, val from: Instant, val to: Instant) {
    init {
        require(tenant.isNotBlank()) { "tenant is blank" }
        require(from.isBefore(to)) { "window from $from is not before to $to" }
        // The database rounds to the microsecond, so a finer window would name another window's invoice.
        require(from.nano % 1000 == 0 && to.nano % 1000 == 0) { "window $from to $to is finer than a microsecond" }
    }
}
