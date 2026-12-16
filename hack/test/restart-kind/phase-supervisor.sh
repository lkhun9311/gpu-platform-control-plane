# The refusal checks need no phase cgroups because they stop before any phase begins.
phase_supervisor_enter() { return 0; }
