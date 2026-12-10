# g7e MIG probe — registration

Written 2026-12-09, before any run.
Amended the same day with an On-Demand market, before any On-Demand run (see "Amendment" below).
Amended 2026-12-10 after a review, before any instance had launched (see "Amendment, 2026-12-10: after the review" below).
Amended 2026-12-10 again with prior evidence, before any instance had launched (see "Amendment, 2026-12-10 (prior evidence)" below).

## The question

Can MIG be enabled on the single GPU of a g7e.2xlarge (NVIDIA RTX PRO 6000 Blackwell Server Edition, 96 GB) in ap-northeast-2, under the driver that ships in the EKS AL2023 NVIDIA AMI (580 branch)?

The g7e.4xlarge carries the same GPU, and a public report already describes MIG enabled on it under an AL2023 NVIDIA AMI (see "Amendment, 2026-12-10 (prior evidence)").
On a g7e.4xlarge this probe reproduces that report under this AMI and in this region; it does not ask a new question.

AWS's EKS MIG page has a table of MIG-capable instance types (`device-management-nvidia-mig.html#mig-capable-instance-types`), and the only g7e size in it is g7e.48xlarge.
The page says nothing about the smaller g7e sizes either way.
Absence from that table is not a statement that they are unsupported, and the public report is about the g7e.4xlarge only, so for the 2xlarge the answer is a measurement.

## What a result claims

Every result names the instance type it was measured on: `instance.txt` and the `instance_type=` line of `verdict.txt`.

- On a g7e.2xlarge, MIG_OK or MIG_REFUSED is the new finding: whether MIG can be enabled on that size under this AMI.
- On a g7e.4xlarge, MIG_OK reproduces NVIDIA/mig-parted#368 here, under this AMI and in ap-northeast-2, and is not a new finding.
  It says nothing about the 2xlarge.
- On a g7e.4xlarge, MIG_REFUSED disagrees with that report, under a different AMI release than the one it names; it is reported as that disagreement, not as a refutation of the report.
- INCONCLUSIVE, on either size, answers nothing.

What no result here claims: isolation between workloads on different slices.
The probe stops at enabling MIG, creating GPU instances, listing them, and one small CUDA allocation on each MIG device in turn.
No two workloads run at once, nothing measures interference between slices, and no tenant boundary is tested.

## What runs

- `hack/mig-probe/probe.sh` runs on the laptop: gates, one launch (Spot by default, On-Demand with `MIG_MARKET=on-demand`), the wait, evidence retrieval and teardown.
  It uses `hack/lib/spot-run.sh` for the account check, the AMI, zones, subnet, launch, termination and the sweeper's deadline tag.
  For On-Demand it uses `hack/lib/train-session.sh` for the list-price gate and the quota headroom gate.
- `hack/mig-probe/on-instance.sh` runs on the instance as root from a systemd unit the user-data installs.
  It is a unit rather than the user-data itself because cloud-init runs user-data once and the probe may need one reboot.

There is no SSH and no SSM session.
As in every other single-instance runner here, the instance writes its evidence to a private, seven-day S3 bucket.
It also writes `MIGPROBE|` lines to the serial console, which the laptop reads with `get-console-output` when no upload arrives.
Only those lines are kept; the rest of the console (it carries addresses) is never written to a file.

## The instance, the AMI and the price

| | |
|---|---|
| AMI | `/aws/service/eks/optimized-ami/1.35/amazon-linux-2023/x86_64/nvidia/recommended/image_id`, resolved at run time; its name must match `amazon-eks-node-al2023-x86_64-nvidia-1.35-v*`. On 2026-12-09 it was `amazon-eks-node-al2023-x86_64-nvidia-1.35-v20261204`. |
| Market | `MIG_MARKET=spot` (the default) or `MIG_MARKET=on-demand`; any other value is refused. |
| Spot candidates, in order | g7e.2xlarge in 2b, g7e.2xlarge in 2a, g7e.4xlarge in 2b, g7e.4xlarge in 2a (the 2xlarge first since the prior-evidence amendment) |
| Spot ceiling | $3.50/h. A candidate is tried only if it is offered in its zone and its live Spot price is at or under the ceiling. The ceiling is also the launch's MaxPrice. The G and VT Spot quota must be at least 16 vCPU. |
| On-Demand candidates, in order | g7e.2xlarge in 2a, g7e.2xlarge in 2b, g7e.4xlarge in 2a, g7e.4xlarge in 2b |
| On-Demand ceiling | $5.00/h against the list price from the Pricing API (us-east-1 endpoint; Seoul, Linux, Shared, NA, Used), read per type at the gate. A type is tried only if its price is at or under the ceiling and the G and VT On-Demand quota (L-DB2E81BA) has room for its default vCPU (8 or 16) beside every G and VT On-Demand instance running. On-Demand has no MaxPrice, so the list price is the charge. |
| Moving on | Only on a capacity answer (`InsufficientInstanceCapacity`). Any other launch refusal stops the probe, `MaxSpotInstanceCountExceeded` included: it is the account's Spot quota, not the zone's capacity. |
| Network | The default subnet of the zone (public IP, no NAT charge), with a security group of the probe's own that admits nothing inbound. The default group in gpu-lab admits all TCP. |
| Disk | The AMI's 20 GB root. `spot_launch` maps `/dev/sda1`, which on this AMI (root `/dev/xvda`) adds a second, unused 20 GB gp3 volume, deleted on termination. |

Spot prices read on 2026-12-09 (read-only): g7e.4xlarge 2b $2.68, 2a $2.99; g7e.2xlarge 2b $2.45, 2a $3.72.
At those prices g7e.2xlarge in 2b and both g7e.4xlarge candidates pass the gate, and g7e.2xlarge in 2a does not.
On-Demand list prices read the same day (read-only): g7e.2xlarge $4.13, g7e.4xlarge $4.92; both under $5.00, with 0 of 128 On-Demand G and VT vCPU in use.

## The steps on the instance

Each step's output is kept as `b<boot>-<name>.txt` and its exit code in `steps.tsv`.

1. Arm `shutdown -h` for 30 minutes after the first boot (re-armed with the time left on every boot).
2. Wait up to 600 s of elapsed time for `nvidia-smi -L`, each call cut at what is left of the 600 s; if it never answers, keep `lsmod`, the NVIDIA units and `dmesg`, and stop.
   Every read of the MIG mode is one `--format=csv,noheader` query cut at 30 s, kept as that step's evidence (stdout and stderr apart) and used for the decision.
   Only stdout is parsed: it must be one row of two fields, each trimmed at its ends only.
   The read at the finish disables MIG if either field says `Enabled`, even when the other is unknown.
   Every driver call that times out is killed 10 s after its TERM, since a call stuck in the driver can ignore TERM.
3. `nvidia-smi -q`, and a CSV of name, driver, VBIOS, MIG current/pending, display mode and bus id.
4. The NVIDIA, DCGM and Fabric Manager units, so a process holding the GPU can be named.
5. `nvidia-smi -i 0 -mig 1`.
6. If MIG is pending rather than current: stop `nvidia-persistenced`, `nvidia-smi -i 0 -r`, re-read.
   If still not current: one reboot, then re-read on boot 2.
   If boot 2 reads the mode as neither current nor pending, the reboot dropped the pending enable rather than refusing it (a reboot reloads the driver, and whether a pending enable survives that on this card is not documented).
   Boot 2 then runs `nvidia-smi -i 0 -mig 1` once more, and if that is pending, one more persistence stop and reset; there is never a second reboot.
7. `nvidia-smi mig -lgip`.
8. `nvidia-smi mig -cgi 2g.48gb,2g.48gb -C`.
   If that fails, one GPU instance of the first profile `-lgip` lists, so a wrong profile name does not void the run.
9. `nvidia-smi mig -lgi`, `-lci`, `nvidia-smi -L`.
10. A CUDA check on each MIG device: a Python ctypes call into `libcuda.so.1` (part of the driver, so nothing is downloaded) that creates a context, allocates 64 MiB, writes it and reads it back.
    If the AMI has no `python3`, the check is skipped and the verdict says so.
11. Disable: `nvidia-smi mig -dci`, `-dgi`, `nvidia-smi -i 0 -mig 0`, re-read the mode.
12. Upload the evidence, then the `DONE` marker, print the verdict to the console, and halt (the instance terminates on halt).

## The verdicts

- **MIG_OK**: the mode reads Enabled as current, at least one GPU instance was created, `nvidia-smi -L` lists at least one MIG device, and the CUDA check passed on every one (or was skipped, which the detail says).
  The detail names the profile used and the boot on which MIG became current.
- **MIG_REFUSED**: on boot 1, `nvidia-smi -i 0 -mig 1` left a mode the driver reported as neither current nor pending (the detail quotes its exit code and its exact text), or the mode still read pending, not current, after a reset and a reboot.
  A mode the driver could not report is never a refusal: only `Enabled`, `Disabled` and `[N/A]` count as a reading, and any other text in a field is an unreadable mode.
- **INCONCLUSIVE**: anything else — the driver never answered, the mode could not be read after the enable or after the reboot, the reboot dropped the pending enable and the second enable on boot 2 did not make it current, no GPU instance could be created even with the listed profile, MIG devices were listed but the CUDA check failed, the instance's deadline passed, or no verdict came back.

The laptop reads the verdict from the uploaded evidence, or from the console if no usable upload arrived, and records which in `verdict.txt` (`source=`).
The upload is the source only when the archive unpacked without error and its `verdict=` is one of the three verdicts.
Otherwise the console is read once more before the verdict falls back to INCONCLUSIVE.
The kept console file is the union of the probe's lines from every console window read, so a verdict seen in one window and `DONE` in a later one are both kept, and `DONE` ends the wait.
A verdict from the console only is still the instance's verdict, but its step outputs are missing.

## What ends the instance

Three mechanisms, each independent of the other two:

1. The instance halts itself 30 minutes after its first boot, re-armed on the second boot, and it launches with shutdown behaviour `terminate`.
2. The termination sweeper (`gpu-platform-study-sweeper`, every 5 minutes) terminates it once its `study-deadline` tag passes, set to the launch request plus 40 minutes.
   The probe refuses to buy unless the sweeper is Active, its rule is `ENABLED rate(5 minutes)`, and it ran at least 4 times without error in the last 30 minutes.
3. The probe's EXIT, INT and TERM traps terminate it, and its wait gives up 35 minutes after the request.
   The traps then confirm the state with a direct `describe-instances` query and list every live instance tagged `purpose=mig-probe`; anything but `terminated` and an empty list fails the probe with `TERMINATION UNCONFIRMED`.

The first two run in AWS, so a laptop that sleeps, loses its shell or its credentials does not change them.
What none of them covers: a reboot whose second boot never starts the unit loses mechanism 1 for that boot, leaving 2 and 3.

## Cost — Spot

| | |
|---|---|
| Expected | Boot and driver about 3–5 min, the steps about 2 min, one reboot if needed about 3 min, halt about 1 min: 10–15 min at about $2.45/h (2xlarge in 2b) to $2.68/h (4xlarge in 2b), **about $0.40–0.70**. |
| Laptop alive, instance stuck | The wait ends at 35 min and the trap terminates: at most about 37 min at the $3.50 MaxPrice, **at most about $2.20**. |
| Laptop gone, instance stuck | The sweeper ends it by 45 min after the request: **at most about $2.65**. |
| Besides | Two 20 GB gp3 volumes and a public IPv4 for under an hour, and a few kilobytes in S3: under $0.02. |

## Cost — On-Demand

| | |
|---|---|
| Expected | The same 10–15 min at $4.13/h (2xlarge) or $4.92/h (4xlarge): **about $1–2**, including the one-minute minimum and the halt. |
| Laptop alive, instance stuck | About 37 min at the list price: **at most about $3.05**. |
| Laptop gone, instance stuck | The sweeper ends it by 45 min after the request: 45 min × $5.00 ceiling, **about $3.75**. |

## Amendment, 2026-12-09: the On-Demand market

The first approved run (`runs/20261209T134749Z`) launched nothing.
Every Spot candidate that passed the gate answered InsufficientInstanceCapacity, and AWS's message for g7e.2xlarge said capacity existed in ap-northeast-2a.
That is why the On-Demand candidates start with g7e.2xlarge in 2a.
Everything else is unchanged: the AMI, the steps, the verdicts, the three ways the instance ends, the deadline tag and the evidence handling.

## Amendment, 2026-12-10: after the review

No instance had launched: all six runs of 2026-12-09 ended on capacity answers.
Changed: a mode that cannot be read is INCONCLUSIVE, not MIG_REFUSED; boot 2 enables once more when the reboot dropped the pending enable, and that path ends in MIG_OK or INCONCLUSIVE only; the driver wait and the mode reads are bounded in time; `MaxSpotInstanceCountExceeded` stops the probe; one probe runs at a time across both markets; the run directory keeps no compressed archive and carries `SHA256SUMS`.
Unchanged: the AMI, the candidates, the ceilings, the other steps and verdicts, and the three ways the instance ends.

## Amendment, 2026-12-10 (prior evidence)

Written before any instance had launched: the six runs of 2026-12-09 ended on capacity answers, and none has run since.

A public report answers the question for the g7e.4xlarge: NVIDIA/mig-parted#368, "[Bug]: Mig-Manager restarts kubelet" (https://github.com/NVIDIA/mig-parted/issues/368), opened 2026-04-29 and closed 2026-08-28.
Its environment table gives EKS 1.34, the AL2023 NVIDIA-accelerated EKS AMI `al2023@v20260409`, Karpenter, a `g7e.4xlarge` (NVIDIA RTX PRO 6000 Blackwell Server Edition), and an R580+ driver installed by the AMI.
Its goal is four `1g.24gb` MIG partitions (the `all-1g.24gb` profile) for DRA scheduling.
The bug it reports is the GPU Operator's mig-manager restarting kubelet while the node is still starting, which on the AL2023 cgroup v2 hierarchy left nodes permanently NotReady.
Its workaround, which it says runs in production, disables mig-manager and applies the layout from cloud-init user data with `nvidia-mig-parted apply` and empty hooks, before kubelet starts.
It reports an eight-pod CUDA workload across the four slices, four distinct MIG UUIDs, and stability across Karpenter node replacements over a multi-week test environment.
The issue does not name a region.
It was closed for inactivity after a maintainer asked for logs to check the root-cause analysis; the maintainer's questions are about the root cause of the NotReady nodes, not about whether MIG can be enabled on this instance.
These are the reporter's statements, not measurements of ours.

So, before any run:

- A g7e.4xlarge result is a reproduction of #368 under this probe's AMI (EKS 1.35, resolved at run time; `v20261204` on 2026-12-09, not the report's `v20260409`) and in ap-northeast-2.
- The g7e.2xlarge is the open unknown, and the question above is narrowed to it.
- Both markets now try the g7e.2xlarge first, each zone fallback as before; the On-Demand order already did, and the Spot order is changed to g7e.2xlarge in 2b, g7e.2xlarge in 2a, g7e.4xlarge in 2b, g7e.4xlarge in 2a.
  The Spot gate now walks the types in the candidates' order, so the order it passes on is the registered one.
- `verdict.txt` gains an `instance_type=` line, so a result names the size it was measured on.
- "What a result claims" is added, and it says that workload isolation across slices is not tested.

Unchanged: the AMI, the ceilings, the Spot quota gate (16 vCPU, since a 4xlarge can still be launched), the steps on the instance, the verdicts and their conditions, the three ways the instance ends, and the evidence handling.

## Refusals before anything is bought

Not detached under systemd (`INVOCATION_ID` unset); `MIG_MARKET` neither `spot` nor `on-demand`; `SESSION_CONFIRM` not `yes`; `AWS_PROFILE` not `gpu-lab`; `AWS_REGION` or `AWS_DEFAULT_REGION` set to anything but ap-northeast-2; credentials in the environment or another account; `INSTANCE_TYPE`, `MAX_SPOT_PRICE`, `ZONE` or `AMI_ID` set; another mig probe running on this machine, in either market (a `flock` on `~/.cache/gpu-platform-mig-probe.lock`, held until the teardown ends); git unable to read the probe's scripts or name the commit; the probe's scripts differing from the commit; an output directory that exists (left untouched); an AMI that is not the EKS 1.35 AL2023 NVIDIA one; no candidate under the ceiling; a G and VT Spot quota under 16 vCPU (Spot); no type with On-Demand quota headroom (On-Demand); the sweeper not running; credentials expiring within 70 minutes; an earlier `purpose=mig-probe` instance still live.

## How to run it

Only with the owner's explicit approval.

```
systemd-run --user --unit=mig-probe --same-dir -p KillMode=process --setenv=PATH="$PATH" --setenv=AWS_PROFILE=gpu-lab --setenv=SESSION_CONFIRM=yes bash hack/mig-probe/probe.sh
```

On-Demand:

```
systemd-run --user --unit=mig-probe-od --same-dir -p KillMode=process --setenv=PATH="$PATH" --setenv=AWS_PROFILE=gpu-lab --setenv=SESSION_CONFIRM=yes --setenv=MIG_MARKET=on-demand bash hack/mig-probe/probe.sh
```

Follow it with `journalctl --user -u mig-probe -f`, or read `hack/mig-probe/runs/<UTC>/session.log`.
The run directory's `verdict.txt` is the answer and `instance/evidence/` holds every step.

Before committing a run directory: on every exit, refusals included, the probe replaces in the files it keeps the account id (any 12-digit number), ARNs, SSO role names, IPv4 addresses, EC2 resource ids (`i-`, `sg-`, `subnet-`, `vpc-` …) and home directories, and then writes `SHA256SUMS`.
The evidence archive is downloaded outside the run directory and only its unpacked files are kept, because the replacement cannot read inside a compressed file.
Ids that sit next to each other on one line are all replaced.
A replacement or a manifest that fails fails the run with `EVIDENCE NOT SEALED`, even when the teardown was verified.
`SHA256SUMS` is what makes `hack/check-evidence-identifiers.sh --staged` treat the directory as an evidence archive and check the staged files again.

## Rehearsals

- `hack/test/check-mig-probe-instance.sh` runs `on-instance.sh` against a stub `nvidia-smi` through fifteen card behaviours, including a mode that cannot be read, a pending enable the reboot drops, and driver calls that hang.
- `hack/test/check-mig-probe-session.sh` runs `probe.sh` against a stub `aws`: every refusal, the whole probe, the zone fallbacks, the console-only path and the failed teardowns.
  The 2xlarge is launched first in both markets, a zone fallback stays within the 2xlarge, the 4xlarge is launched only when neither 2xlarge zone has capacity, and the verdict names the type.
  For On-Demand: an unknown market, a price over $5.00, too little quota, the whole probe (no market options, 2xlarge in 2a first) and the fallback to the 4xlarge when the 2xlarge is over the ceiling.
  Also: a second probe while one holds the lock, a copy outside git, a Spot quota refusal, a lost launch found or not found by reconciliation, a marker with no evidence, an output directory whose name holds shell characters, and a run with real-shaped ids staged through `hack/check-evidence-identifiers.sh`.
