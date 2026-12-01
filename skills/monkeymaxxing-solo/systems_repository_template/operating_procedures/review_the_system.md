# Review the system

**When:** the person asks, such as "Review my system" or "How is my
system?", or at a monthly check-in the person chose. No review is
required: every check that fails already sends an alert, security updates
install every day, and the weekly local restore check proves the backups.

**What this does:** you look at what happened since the last review: the
alerts, a waiting reboot, the restore test's result, the backups, the disk
and memory, the open checklist items, and whether Solo still fits. You fix
what you can, and the person decides the rest.

**Who acts:** you check everything. The person reads one short report and
answers its questions.

## Steps

1. **Read the server's state.** Read only: change nothing yet. `HOURS` is
   the time since the last review, in hours: the date of the last commit
   that `git log --grep '^Review the system'` finds, or 720 (30 days) when
   there was none.

   ```sh
   # On the laptop, in the systems repository.
   ssh -F ssh/config root@10.20.1.1 'mmwatchdog status; mmwatchdog events --last HOURSh; cat /var/lib/solo-restore-check/last-result.json; runuser -u postgres -- pgbackrest --stanza=main info; df -h / /var/lib; free -m; test -f /var/run/reboot-required && cat /var/run/reboot-required.pkgs; apt list --upgradable 2>/dev/null | tail -n +2'
   ```

   Read `mmwatchdog --help` for the installed release first, when a
   command above differs.

   **Check:** you know the alerts since the last review, the restore
   test's result and date, the newest full backup, the free disk and
   memory, whether a reboot waits, and what updates wait.

2. **Check the outside.** Each app's public health URL answers `200`. The
   outside alarm got a check-in in the last minutes:
   `/usr/local/sbin/send_outside_alarm_check_in.py` ran without error in
   `journalctl -u solo_outside_alarm_check_in.service -n 5` on `solo01`.

3. **Check the open items.** In `monkeymaxxing_solo_checklist.yml`, find
   each `open` item whose event has happened, such as the first reboot
   after updates. Check it, and record the result. An item stays `done`
   once its verification passed.

4. **Check whether Solo still fits.** Compare the time since the last
   review with `what_solo_leaves_out` in the checklist: memory near the
   limit at releases, an outage that a rebuild made too long, or a second
   person who manages the server. Name a reason to move to the
   Monkeymaxxing Stack in one line, only when one applies.

5. **Report, in at most 15 lines,** in the person's words:

   > Your system since the last review: no alerts, the restore test passed on Sunday, and the newest full backup is from Sunday 01:00 UTC.
   > A kernel update waits for a reboot. I reboot it in your window, Tuesday at 11 pm your time, unless you say otherwise.
   > Disk: 31% used. Memory at releases: enough room.
   > Nothing for you to do.

   Ask only what the person must decide. Then do what was agreed, such as
   [Reboot after updates](reboot_after_updates.md) in the window, and
   update the README's next actions. Commit with a message that starts
   with `Review the system`, so the next review knows where to start.

## Why it works this way

**No review is a duty.** Each check alerts the person when it fails, so a
healthy system needs no regular look. A review on request catches the slow
things no single alert names: a disk that fills over months, or a system
that outgrows one server.

**No new-release report.** A stable system upgrades only for a reason: a
flaw that attackers exploit, support that ends, or something the person
needs. A routine new Solo version needs nothing from the person, so the
review does not mention it.
