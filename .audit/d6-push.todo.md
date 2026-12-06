# D6 push port (Feature playbook)
- [x] 1. Trace the affected subsystem.
- [x] 2. architect for the shape. (inline: Service per db, Sender/APNs/FCM interfaces, routes.go, mount_push.go)
- [x] 3. Throughput checkpoint: blocking first steps = webpush crypto + service; independent = harness scenario after Go builds; shared state = shared worktree, own package only; one worker (me): code-coupled, no commits allowed so no delegate worktrees.
- [ ] 4. Delegate code-writing. skip: I am the delegate; shared worktree, commits forbidden, so I own the diff.
- [x] 5. Verify: go tests both backends, interop Rust key, diffharness Rust vs Rust and Rust vs Go (sqlite + pg).
- [ ] 6. Rebase into commits. skip: commits forbidden by brief.
- [ ] 7. interrogate. skip: design not contested (direct port).
- [ ] 8. Opening a PR. skip: parent owns shipping.
