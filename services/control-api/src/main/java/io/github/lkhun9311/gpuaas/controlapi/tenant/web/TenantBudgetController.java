package io.github.lkhun9311.gpuaas.controlapi.tenant.web;

import com.fasterxml.jackson.annotation.JsonProperty;
import com.fasterxml.jackson.core.JsonParser;
import com.fasterxml.jackson.databind.DeserializationContext;
import com.fasterxml.jackson.databind.annotation.JsonDeserialize;
import com.fasterxml.jackson.databind.deser.std.NumberDeserializers;
import com.fasterxml.jackson.databind.deser.std.StdDeserializer;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.port.TenantBudgetUseCase;
import io.swagger.v3.oas.annotations.media.Schema;
import java.io.IOException;
import java.math.BigDecimal;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.security.core.annotation.AuthenticationPrincipal;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PutMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RestController;

/** The REST adapter for a tenant's monthly budget. */
@RestController
public class TenantBudgetController {

    /**
     * @param monthlyUsd null takes the budget away, so it is required: a missing or misspelled field must not be read as that null
     */
    public record SetBudget(
            @Schema(types = {"number", "null"}) @JsonProperty(required = true) @JsonDeserialize(using = Amount.class) BigDecimal monthlyUsd) {}

    /** Jackson reads a blank string and the text "null" as null, and either would then take the budget away. */
    static final class Amount extends StdDeserializer<BigDecimal> {

        Amount() {
            super(BigDecimal.class);
        }

        @Override
        public BigDecimal deserialize(JsonParser p, DeserializationContext context) throws IOException {
            // A JSON null does not come here, so nothing that does may end as one.
            BigDecimal amount = NumberDeserializers.BigDecimalDeserializer.instance.deserialize(p, context);
            return amount != null ? amount : context.reportInputMismatch(this, "monthlyUsd is no amount");
        }
    }

    private final TenantBudgetUseCase budgets;

    public TenantBudgetController(TenantBudgetUseCase budgets) {
        this.budgets = budgets;
    }

    @GetMapping("/api/v1/tenants/{tenant}/budget")
    @PreAuthorize("@access.canReadTenant(authentication, #tenant)")
    public TenantBudgetUseCase.Budget budget(@PathVariable String tenant) {
        return budgets.budget(tenant);
    }

    /** The platform's to change, as every other limit of a tenant is. */
    @PutMapping("/api/v1/tenants/{tenant}/budget")
    @PreAuthorize("@access.isAdmin(authentication)")
    public TenantBudgetUseCase.Budget setBudget(@AuthenticationPrincipal Caller caller, @PathVariable String tenant,
            @RequestBody SetBudget body) {
        return budgets.set(caller, tenant, body.monthlyUsd());
    }
}
