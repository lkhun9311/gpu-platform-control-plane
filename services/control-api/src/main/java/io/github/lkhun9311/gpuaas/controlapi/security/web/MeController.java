package io.github.lkhun9311.gpuaas.controlapi.security.web;

import io.github.lkhun9311.gpuaas.controlapi.security.Access;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import org.springframework.security.core.annotation.AuthenticationPrincipal;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RestController;

/** Tells a caller what it may see, so a front end asks instead of keeping a copy of the roles. */
@RestController
public class MeController {

    /**
     * What the caller is to this API.
     *
     * @param admin whether it sees every tenant
     * @param tenant the one tenant it is bound to; null for a caller that is bound to none
     * @param chat whether it may chat with that tenant's models
     */
    public record Me(boolean admin, String tenant, boolean chat) {}

    private final Access access;

    public MeController(Access access) {
        this.access = access;
    }

    @GetMapping("/api/v1/me")
    public Me me(@AuthenticationPrincipal Caller caller) {
        return new Me(access.isAdmin(caller), caller.tenant(), access.canChat(caller));
    }
}
