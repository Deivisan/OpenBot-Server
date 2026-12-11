//! Supervision for the daemon's background tasks.
//!
//! Every long-lived task the host spawns (scheduler, remote publish,
//! idle reaper, update poll, warm-up) used to be a bare `tokio::spawn`:
//! if it panicked or returned early, nothing noticed and the service it
//! provided was silently gone until the next restart. [`spawn_supervised`]
//! owns the task instead: a panic or an unexpected exit is logged loudly
//! and the task is restarted with capped exponential backoff.
//!
//! Honest limit: the workspace release profile sets `panic = "abort"`,
//! so in a release build a panic anywhere still takes the whole daemon
//! down (the watchdog then resurrects it) and no `JoinError` is ever
//! produced. Supervision therefore covers early returns in every build
//! and panics in unwind builds (dev/test); containing panics in release
//! would need a profile change, which is a workspace-level decision.

use std::future::Future;
use std::time::{Duration, Instant};

use tokio::task::JoinHandle;

/// First restart delay; doubles per consecutive failure up to the cap.
const RESTART_BASE: Duration = Duration::from_secs(1);
const RESTART_CAP: Duration = Duration::from_secs(30);
/// A run at least this long counts as healthy: the next failure starts
/// the backoff from the base again instead of from wherever it left off.
const HEALTHY_RUN: Duration = Duration::from_secs(60);

/// When a supervised task may come back.
#[derive(Clone, Copy)]
pub struct Policy {
    /// Restart after a normal return. True for loops that should never
    /// end (scheduler, reaper, poll); false for finite work (warm-up)
    /// and for `remote::run`, which returns on purpose when Signal is
    /// held off and must not be resurrected into a register loop.
    pub restart_on_exit: bool,
    /// Cap on restarts (`None` = restart forever, with backoff).
    pub max_restarts: Option<u32>,
}

impl Policy {
    pub const LOOP: Self = Self {
        restart_on_exit: true,
        max_restarts: None,
    };
    pub const FINITE: Self = Self {
        restart_on_exit: false,
        max_restarts: Some(3),
    };
}

/// How one run of a supervised task ended.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum Outcome {
    Exited,
    Panicked,
    Cancelled,
}

/// Pure restart decision, split out for unit tests.
fn should_restart(policy: Policy, outcome: Outcome, restarts_done: u32) -> bool {
    if outcome == Outcome::Cancelled {
        return false;
    }
    if outcome == Outcome::Exited && !policy.restart_on_exit {
        return false;
    }
    match policy.max_restarts {
        Some(max) => restarts_done < max,
        None => true,
    }
}

/// Pure restart delay for the `attempt`-th consecutive failure (0-based).
fn restart_delay(attempt: u32) -> Duration {
    // 1 s << 5 = 32 s already exceeds the cap; clamp the shift there.
    RESTART_BASE
        .saturating_mul(1u32 << attempt.min(5))
        .min(RESTART_CAP)
}

/// Human-readable panic payload for the log line. Never includes task
/// data beyond what the panic message itself carries.
fn panic_message(payload: &(dyn std::any::Any + Send)) -> String {
    if let Some(text) = payload.downcast_ref::<&str>() {
        (*text).to_string()
    } else if let Some(text) = payload.downcast_ref::<String>() {
        text.clone()
    } else {
        "non-string panic payload".to_string()
    }
}

/// Aborts the wrapped task when dropped. A dropped `JoinHandle` only
/// detaches, so a supervisor (or watcher) that is itself aborted would
/// otherwise leave its inner task running unsupervised.
pub struct AbortOnDrop<T>(pub JoinHandle<T>);

impl<T> Drop for AbortOnDrop<T> {
    fn drop(&mut self) {
        self.0.abort();
    }
}

/// A set of background tasks aborted together on drop (daemon shutdown,
/// end of one Signal connection). Without this, per-connection tasks
/// such as the live-event forwarder leaked across reconnects.
#[derive(Default)]
pub struct TaskGuard {
    handles: Vec<JoinHandle<()>>,
}

impl TaskGuard {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn push(&mut self, handle: JoinHandle<()>) {
        self.handles.push(handle);
    }

    pub fn abort_all(&mut self) {
        for handle in self.handles.drain(..) {
            handle.abort();
        }
    }
}

impl Drop for TaskGuard {
    fn drop(&mut self) {
        self.abort_all();
    }
}

/// Spawn `factory` under supervision and return the supervisor's handle.
/// Aborting the supervisor aborts the current run (via [`AbortOnDrop`]).
pub fn spawn_supervised<F, Fut>(
    name: &'static str,
    policy: Policy,
    mut factory: F,
) -> JoinHandle<()>
where
    F: FnMut() -> Fut + Send + 'static,
    Fut: Future<Output = ()> + Send + 'static,
{
    tokio::spawn(async move {
        let mut restarts_done: u32 = 0;
        let mut consecutive_failures: u32 = 0;
        loop {
            let started = Instant::now();
            // `run` stays alive across the await so aborting this
            // supervisor drops it and aborts the inner task with it.
            let mut run = AbortOnDrop(tokio::spawn(factory()));
            let outcome = match (&mut run.0).await {
                Ok(()) => Outcome::Exited,
                Err(error) if error.is_cancelled() => Outcome::Cancelled,
                Err(error) => {
                    let message = error
                        .try_into_panic()
                        .map(|payload| panic_message(&*payload))
                        .unwrap_or_else(|_| "unknown join error".to_string());
                    eprintln!("[supervise] task {name} panicked: {message}");
                    Outcome::Panicked
                }
            };
            if started.elapsed() >= HEALTHY_RUN {
                consecutive_failures = 0;
            }
            if !should_restart(policy, outcome, restarts_done) {
                if outcome != Outcome::Cancelled {
                    eprintln!(
                        "[supervise] task {name} ended ({outcome:?}) after {restarts_done} restart(s); not restarting"
                    );
                }
                return;
            }
            let delay = restart_delay(consecutive_failures);
            consecutive_failures = consecutive_failures.saturating_add(1);
            restarts_done = restarts_done.saturating_add(1);
            eprintln!(
                "[supervise] task {name} ended ({outcome:?}); restarting in {delay:?} (restart {restarts_done})"
            );
            tokio::time::sleep(delay).await;
        }
    })
}

/// Spawn a short-lived task whose panic is logged instead of vanishing
/// (per-message RPC handlers, streaming chat). No restart: the work is
/// tied to one request/connection that is already gone.
pub fn spawn_logged<Fut>(name: &'static str, future: Fut) -> JoinHandle<()>
where
    Fut: Future<Output = ()> + Send + 'static,
{
    tokio::spawn(async move {
        if let Err(error) = tokio::spawn(future).await {
            if !error.is_cancelled() {
                let message = error
                    .try_into_panic()
                    .map(|payload| panic_message(&*payload))
                    .unwrap_or_else(|_| "unknown join error".to_string());
                eprintln!("[supervise] task {name} panicked: {message}");
            }
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;

    #[test]
    fn restart_decision_follows_policy_and_cap() {
        // Loops restart on exit and on panic, never on cancellation.
        assert!(should_restart(Policy::LOOP, Outcome::Exited, 0));
        assert!(should_restart(Policy::LOOP, Outcome::Panicked, 100));
        assert!(!should_restart(Policy::LOOP, Outcome::Cancelled, 0));
        // Finite work restarts only after a panic, and only up to the cap.
        assert!(!should_restart(Policy::FINITE, Outcome::Exited, 0));
        assert!(should_restart(Policy::FINITE, Outcome::Panicked, 0));
        assert!(should_restart(Policy::FINITE, Outcome::Panicked, 2));
        assert!(!should_restart(Policy::FINITE, Outcome::Panicked, 3));
    }

    #[test]
    fn restart_delay_doubles_to_the_cap() {
        assert_eq!(restart_delay(0), Duration::from_secs(1));
        assert_eq!(restart_delay(1), Duration::from_secs(2));
        assert_eq!(restart_delay(4), Duration::from_secs(16));
        assert_eq!(restart_delay(5), RESTART_CAP);
        assert_eq!(restart_delay(100), RESTART_CAP);
    }

    #[test]
    fn panic_message_reads_string_payloads() {
        let text: Box<dyn std::any::Any + Send> = Box::new("boom");
        assert_eq!(panic_message(&*text), "boom");
        let owned: Box<dyn std::any::Any + Send> = Box::new("boom".to_string());
        assert_eq!(panic_message(&*owned), "boom");
        let other: Box<dyn std::any::Any + Send> = Box::new(42u32);
        assert_eq!(panic_message(&*other), "non-string panic payload");
    }

    #[tokio::test]
    async fn panicking_loop_task_is_restarted() {
        let runs = Arc::new(AtomicUsize::new(0));
        let counter = Arc::clone(&runs);
        let supervisor = spawn_supervised("test-panic", Policy::LOOP, move || {
            let counter = Arc::clone(&counter);
            async move {
                if counter.fetch_add(1, Ordering::SeqCst) == 0 {
                    panic!("first run dies");
                }
                std::future::pending::<()>().await;
            }
        });
        // First run panics at once; the restart waits out the 1 s base
        // delay, so allow generous time but fail instead of hanging.
        let restarted = tokio::time::timeout(Duration::from_secs(10), async {
            while runs.load(Ordering::SeqCst) < 2 {
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
        })
        .await;
        supervisor.abort();
        assert!(restarted.is_ok(), "task was not restarted after panic");
    }

    #[tokio::test]
    async fn finite_task_is_not_restarted_after_normal_exit() {
        let runs = Arc::new(AtomicUsize::new(0));
        let counter = Arc::clone(&runs);
        let supervisor = spawn_supervised("test-finite", Policy::FINITE, move || {
            let counter = Arc::clone(&counter);
            async move {
                counter.fetch_add(1, Ordering::SeqCst);
            }
        });
        tokio::time::timeout(Duration::from_secs(5), supervisor)
            .await
            .expect("supervisor finishes with the finite task")
            .expect("supervisor itself does not panic");
        assert_eq!(runs.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    async fn aborting_the_supervisor_aborts_the_inner_task() {
        let dropped = Arc::new(AtomicUsize::new(0));
        struct CountDrop(Arc<AtomicUsize>);
        impl Drop for CountDrop {
            fn drop(&mut self) {
                self.0.fetch_add(1, Ordering::SeqCst);
            }
        }
        let counter = Arc::clone(&dropped);
        let supervisor = spawn_supervised("test-abort", Policy::LOOP, move || {
            let guard = CountDrop(Arc::clone(&counter));
            async move {
                let _guard = guard;
                std::future::pending::<()>().await;
            }
        });
        tokio::time::sleep(Duration::from_millis(100)).await;
        supervisor.abort();
        let aborted = tokio::time::timeout(Duration::from_secs(5), async {
            while dropped.load(Ordering::SeqCst) == 0 {
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
        })
        .await;
        assert!(aborted.is_ok(), "inner task survived supervisor abort");
    }
}
