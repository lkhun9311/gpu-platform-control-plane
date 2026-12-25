package io.github.lkhun9311.gpuaas.controlapi.config;

import java.util.List;
import java.util.regex.Pattern;

/**
 * The one kind of caller an issuer is trusted to name.
 *
 * <p>The kinds differ in what a subject proves, so each states what a binding of it must look like.
 * A binding of another shape is a mistake that would otherwise wait, unseen, for an issuer to sign that subject.
 */
public enum CallerKind {

    /** Someone who signs in, as Google's ID tokens name them: by an opaque number that is never given to anyone else. */
    PERSON {
        @Override
        String objection(TokenProperties.TokenCaller caller) {
            return caller.subject().contains("@") || caller.subject().contains(":")
                    ? "the subject of a person is the issuer's opaque identifier, not an email address or a workload" : null;
        }
    },

    /** A job of a CI platform, as GitHub Actions names it: by its repository and either its branch or its environment. */
    PIPELINE {
        @Override
        String objection(TokenProperties.TokenCaller caller) {
            if (BRANCH.matcher(caller.subject()).matches()) {
                return null;
            }
            if (!ENVIRONMENT.matcher(caller.subject()).matches()) {
                return "the subject of a pipeline is a repository with a branch or an environment";
            }
            // A subject that names the environment leaves the branch out, and any branch may ask to run in it.
            return caller.claims().stream().anyMatch(c -> c.name().equals("ref"))
                    ? null : "a pipeline bound by its environment must also pin the ref claim";
        }
    },

    /** A workload of a Kubernetes cluster, by its ServiceAccount. */
    WORKLOAD {
        @Override
        String objection(TokenProperties.TokenCaller caller) {
            return ACCOUNT.matcher(caller.subject()).matches()
                    ? null : "the subject of a workload is a ServiceAccount, system:serviceaccount:<namespace>:<name>";
        }
    };

    private static final Pattern BRANCH = Pattern.compile("repo:[^:/]+/[^:/]+:ref:refs/.+");
    private static final Pattern ENVIRONMENT = Pattern.compile("repo:[^:/]+/[^:/]+:environment:.+");
    private static final Pattern ACCOUNT = Pattern.compile("system:serviceaccount:[a-z0-9-]+:[a-z0-9.-]+");

    /** The claims that name a person by an address, which can pass to someone else. */
    private static final List<String> ADDRESSES = List.of("email", "preferred_username", "upn");

    /** Why this kind of issuer may not name this caller, without repeating who that is; null when it may. */
    abstract String objection(TokenProperties.TokenCaller caller);

    /** {@link #objection}, and the rule every kind shares. */
    public String refusal(TokenProperties.TokenCaller caller) {
        if (caller.claims().stream().anyMatch(c -> ADDRESSES.contains(c.name()))) {
            return "a caller is known by its subject and not by the email claim or one like it";
        }
        return objection(caller);
    }
}
