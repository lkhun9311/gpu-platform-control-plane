package io.github.lkhun9311.gpuaas.controlapi.key;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.List;
import java.util.UUID;
import org.springframework.http.HttpStatus;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.security.core.annotation.AuthenticationPrincipal;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.ResponseStatus;
import org.springframework.web.bind.annotation.RestController;

@RestController
public class ApiKeyController {

    public record IssueKey(List<String> scopes) {}

    /**
     * An issue or revoke as answered.
     *
     * @param published whether the gateway's Secret already holds this change; false means the change is committed and
     *     the next resync carries it
     */
    public record KeyChange(ApiKeyService.ApiKey key, String secret, long snapshotVersion, boolean published) {}

    private final ApiKeyService keys;
    private final KeySnapshotSync sync;

    public ApiKeyController(ApiKeyService keys, KeySnapshotSync sync) {
        this.keys = keys;
        this.sync = sync;
    }

    @GetMapping("/api/v1/tenants/{tenant}/keys")
    @PreAuthorize("@access.canRead(authentication, #tenant)")
    public List<ApiKeyService.ApiKey> list(@PathVariable String tenant) {
        return keys.list(tenant);
    }

    /** The answer carries the secret, and it is the only answer that ever will. */
    @PostMapping("/api/v1/tenants/{tenant}/keys")
    @ResponseStatus(HttpStatus.CREATED)
    @PreAuthorize("@access.canManageKeys(authentication, #tenant)")
    public KeyChange issue(@AuthenticationPrincipal Caller caller, @PathVariable String tenant,
            @RequestBody(required = false) IssueKey body) {
        ApiKeyService.IssuedKey k = keys.issue(caller, tenant, body == null ? null : body.scopes());
        // The publish runs after the issue's transaction committed, so the Secret never holds a key the database lost.
        return new KeyChange(k.key(), k.secret(), k.snapshotVersion(), sync.publish());
    }

    @PostMapping("/api/v1/tenants/{tenant}/keys/{id}/revoke")
    @PreAuthorize("@access.canManageKeys(authentication, #tenant)")
    public KeyChange revoke(@AuthenticationPrincipal Caller caller, @PathVariable String tenant, @PathVariable UUID id) {
        ApiKeyService.RevokedKey k = keys.revoke(caller, tenant, id);
        return new KeyChange(k.key(), null, k.snapshotVersion(), sync.publish());
    }

    @GetMapping("/api/v1/key-snapshot")
    @PreAuthorize("@access.isAdmin(authentication)")
    public KeySnapshotSync.Status snapshot() {
        return sync.status();
    }

    @PostMapping("/api/v1/key-snapshot/publish")
    @PreAuthorize("@access.isAdmin(authentication)")
    public KeySnapshotSync.Status publish() {
        sync.publish();
        return sync.status();
    }
}
