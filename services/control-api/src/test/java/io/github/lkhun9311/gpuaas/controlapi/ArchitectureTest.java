package io.github.lkhun9311.gpuaas.controlapi;

import static com.tngtech.archunit.lang.syntax.ArchRuleDefinition.classes;
import static com.tngtech.archunit.lang.syntax.ArchRuleDefinition.noClasses;

import com.tngtech.archunit.core.domain.JavaClasses;
import com.tngtech.archunit.core.importer.ClassFileImporter;
import com.tngtech.archunit.core.importer.ImportOption;
import com.tngtech.archunit.lang.ArchRule;
import com.tngtech.archunit.library.freeze.FreezingArchRule;
import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.Test;
import org.springframework.web.bind.annotation.RestController;

/**
 * The target layering of the hexagonal migration, for every feature at once.
 *
 * <p>Each rule is frozen: the violations recorded in {@code src/test/resources/archunit_store} pass, any other fails,
 * and a fixed one drops out of the store on the next run.
 * The store's size is the migration's progress measure (docs/superpowers/specs/2026-12-11-control-api-grpc-design.md).
 *
 * <p>Mutation that turns this red: import {@code org.springframework.http.HttpStatus} into {@code UsageWindow}.
 */
class ArchitectureTest {

    private static final String ROOT = "io.github.lkhun9311.gpuaas.controlapi";

    /** A feature's own package and its ports: what must not know how it is reached or stored. */
    private static final String[] CORE = {
        ROOT + ".[key|usage|tenant|audit|release|compute|maintenance]", ROOT + ".[key|usage|tenant|audit|release|compute|maintenance].port",
        ROOT + ".error"
    };

    private static JavaClasses classes;

    @BeforeAll
    static void load() {
        classes = new ClassFileImporter()
                .withImportOption(ImportOption.Predefined.DO_NOT_INCLUDE_TESTS)
                .importPackages(ROOT);
    }

    @Test
    void coreDependsOnNoTransportOrJdbcType() {
        check(noClasses().that().resideInAnyPackage(CORE)
                .should().dependOnClassesThat().resideInAnyPackage(
                        "org.springframework.web..", "org.springframework.http..", "jakarta.servlet..",
                        "io.grpc..", "com.google.protobuf..",
                        "org.springframework.jdbc..", "java.sql..",
                        ROOT + ".web..", ROOT + ".grpc..", ROOT + ".*.web..", ROOT + ".*.grpc..")
                .as("core (a feature's package and its port) depends on no web, gRPC or JDBC type and no adapter"));
    }

    /** Not frozen: a role read anywhere else is a permission #1091 could not move into the cluster's RBAC. */
    @Test
    void onlyThePermissionsReadACallersRole() {
        noClasses().that().resideOutsideOfPackage(ROOT + ".security")
                // The audit log writes down which role a caller had, and decides nothing by it.
                .and().doNotBelongToAnyOf(AuditLog.class)
                .should().callMethod(Caller.class, "role")
                .as("a caller's role is read in the security package only")
                .check(classes);
    }

    @Test
    void restControllersLiveInAWebPackage() {
        check(classes().that().areAnnotatedWith(RestController.class)
                .should().resideInAPackage(ROOT + ".*.web")
                .as("a REST controller lives in its feature's web package"));
    }

    @Test
    void grpcServicesLiveInAGrpcPackage() {
        check(classes().that().areAssignableTo("io.grpc.BindableService").and().areNotInterfaces()
                .and().resideOutsideOfPackage("io.grpc..")
                // The generated base classes live where protoc puts them; the rule is about the ones written by hand.
                .and().resideOutsideOfPackage(ROOT + ".grpc.v1..")
                .should().resideInAPackage(ROOT + ".*.grpc")
                .allowEmptyShould(true)
                .as("a gRPC service lives in its feature's grpc package"));
    }

    @Test
    void portsDependOnlyOnCore() {
        check(classes().that().resideInAPackage(ROOT + ".*.port")
                .should().onlyDependOnClassesThat().resideInAnyPackage(
                        "java..", ROOT + ".[key|usage|tenant|audit|release|compute|maintenance]",ROOT + ".*.port", ROOT + ".error",
                        ROOT + ".security", ROOT + ".config")
                .as("a port depends only on core types"));
    }

    @Test
    void theTwoInboundAdaptersDoNotKnowEachOther() {
        check(noClasses().that().resideInAPackage(ROOT + ".*.web")
                .should().dependOnClassesThat().resideInAnyPackage(ROOT + ".*.grpc", ROOT + ".grpc")
                .as("a REST adapter does not depend on a gRPC adapter"));
        check(noClasses().that().resideInAnyPackage(ROOT + ".*.grpc", ROOT + ".grpc")
                .should().dependOnClassesThat().resideInAPackage(ROOT + ".*.web")
                .allowEmptyShould(true)
                .as("a gRPC adapter does not depend on a REST adapter"));
    }

    private static void check(ArchRule rule) {
        FreezingArchRule.freeze(rule).check(classes);
    }
}
