use crate::backend::Tag;
use crate::error::{PyroscopeError, Result};
use crate::pyroscope::{PyroscopeAgentBuilder, PyroscopeAgentRunning};
use crate::{PyroscopeAgent, ThreadId};
use lazy_static::lazy_static;
use std::sync::{
    mpsc::{self, Receiver, Sender},
    Mutex,
};

#[derive(Debug, PartialEq, Clone)]
pub enum Signal {
    Kill,
    AddThreadTag(ThreadId, Tag),
    RemoveThreadTag(ThreadId, Tag),
}

const TAG: &str = "pyroscope::ffikit";

lazy_static! {
    static ref SENDER: Mutex<Option<Sender<Signal>>> = Mutex::new(None);
}
pub fn run(agent: PyroscopeAgentBuilder) -> Result<()> {
    let mut sender_holder = SENDER.lock()?;
    if (*sender_holder).is_some() {
        return Err(PyroscopeError::new("FFI channel already initialized"));
    }

    let agent = agent.build()?;

    let agent = agent.start()?;

    let (sender, receiver): (Sender<Signal>, Receiver<Signal>) = mpsc::channel();

    *sender_holder = Some(sender);

    std::thread::spawn(move || {
        while let Ok(signal) = receiver.recv() {
            match signal {
                Signal::Kill => {
                    if let Err(err) = stop(agent) {
                        log::error!(target: TAG, "failed to stop agent {err}");
                    }
                    break;
                }
                Signal::AddThreadTag(thread_id, tag) => {
                    if let Err(err) = agent.add_thread_tag(thread_id, tag) {
                        log::error!(target: TAG, "failed to add tag {err}");
                    }
                }
                Signal::RemoveThreadTag(thread_id, tag) => {
                    if let Err(err) = agent.remove_thread_tag(thread_id, tag) {
                        log::error!(target: TAG, "failed to remove tag {err}");
                    }
                }
            }
        }
    });

    Ok(())
}

pub fn send(signal: Signal) -> Result<()> {
    if let Some(sender) = &*SENDER.lock()? {
        sender.send(signal)?;
    } else {
        return Err(PyroscopeError::new("FFI channel not initialized"));
    }
    Ok(())
}

fn stop(agent: PyroscopeAgent<PyroscopeAgentRunning>) -> Result<()> {
    let result = agent.stop();
    *SENDER.lock()? = None;
    result?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::{Backend, BackendImpl, ReportBatch, ThreadTag};
    use std::time::{Duration, Instant};

    struct AlwaysFailBackend;

    impl Backend for AlwaysFailBackend {
        fn initialize(&mut self) -> Result<()> {
            Ok(())
        }

        fn shutdown(self: Box<Self>) -> Result<()> {
            Ok(())
        }

        fn report(&mut self) -> Result<ReportBatch> {
            Err(PyroscopeError::new("sampler cannot attach"))
        }

        fn add_tag(&self, _tag: ThreadTag) -> Result<()> {
            Ok(())
        }

        fn remove_tag(&self, _tag: ThreadTag) -> Result<()> {
            Ok(())
        }
    }

    fn builder() -> PyroscopeAgentBuilder {
        PyroscopeAgentBuilder::new(
            "http://127.0.0.1:4040",
            "test-app",
            100,
            "rbspy",
            "0.0.0",
            BackendImpl::new(Box::new(AlwaysFailBackend)),
        )
    }

    fn wait_for_sender_cleared() {
        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            if SENDER.lock().unwrap().is_none() {
                return;
            }
            std::thread::sleep(Duration::from_millis(10));
        }
        panic!("FFI sender was not cleared after Signal::Kill");
    }

    #[test]
    fn ffikit_can_stop_and_restart_after_report_error() {
        run(builder()).expect("initial run should succeed");
        send(Signal::Kill).expect("kill should send cleanly");
        wait_for_sender_cleared();

        run(builder()).expect("restart after failed sampler shutdown should succeed");
        send(Signal::Kill).expect("second kill should send cleanly");
        wait_for_sender_cleared();
    }
}
