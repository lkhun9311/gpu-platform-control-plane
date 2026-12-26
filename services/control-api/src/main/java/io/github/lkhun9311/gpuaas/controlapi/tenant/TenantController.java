package io.github.lkhun9311.gpuaas.controlapi.tenant;

import io.github.lkhun9311.gpuaas.controlapi.security.Access;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import jakarta.validation.Valid;
import jakarta.validation.constraints.NotBlank;
import jakarta.validation.constraints.Pattern;
import jakarta.validation.constraints.Size;
import java.util.List;
import org.springframework.http.HttpStatus;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.security.core.annotation.AuthenticationPrincipal;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.ResponseStatus;
import org.springframework.web.bind.annotation.RestController;

@RestController
@RequestMapping("/api/v1/tenants")
public class TenantController {

    /** The slug rule is the database's CHECK, repeated so a bad name is a 400 and not a constraint failure. */
    public record CreateTenant(
            @NotBlank @Pattern(regexp = "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$") String id,
            @NotBlank @Size(max = 200) String displayName) {}

    private final TenantService tenants;
    private final Access access;

    public TenantController(TenantService tenants, Access access) {
        this.tenants = tenants;
        this.access = access;
    }

    @PostMapping
    @ResponseStatus(HttpStatus.CREATED)
    @PreAuthorize("@access.isAdmin(authentication)")
    public TenantService.Tenant create(@AuthenticationPrincipal Caller caller, @Valid @RequestBody CreateTenant body) {
        return tenants.create(caller, body.id(), body.displayName());
    }

    /** An admin sees every tenant and anyone else sees only the one it is bound to. */
    @GetMapping
    public List<TenantService.Tenant> list(@AuthenticationPrincipal Caller caller) {
        if (access.isAdmin(caller)) {
            return tenants.list();
        }
        return tenants.find(caller.tenant()).stream().toList();
    }

    @GetMapping("/{tenant}")
    @PreAuthorize("@access.canReadTenant(authentication, #tenant)")
    public TenantService.Tenant get(@PathVariable String tenant) {
        return tenants.require(tenant);
    }
}
