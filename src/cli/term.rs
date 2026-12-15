//! The no-echo prompt for the API token on a terminal.

use tokio_util::sync::CancellationToken;

use crate::err;
use crate::error::{Error, Result};

/// Whether standard input is a terminal the prompts can use. On Windows that
/// means a console: std's `is_terminal` also counts an msys/Cygwin pty (Git
/// Bash's mintty), whose echo a native program cannot turn off, so the token
/// prompt would fail there. Such a pty is read as plain input instead, as the
/// Go CLI read it.
pub fn stdin_is_terminal() -> bool {
    #[cfg(windows)]
    {
        use windows_sys::Win32::System::Console::{GetConsoleMode, GetStdHandle, STD_INPUT_HANDLE};
        let mut mode = 0u32;
        // SAFETY: plain Win32 calls on the process's own standard input
        // handle, with a valid pointer to a local for the mode.
        unsafe { GetConsoleMode(GetStdHandle(STD_INPUT_HANDLE), &mut mode) != 0 }
    }
    #[cfg(not(windows))]
    {
        use std::io::IsTerminal;
        std::io::stdin().is_terminal()
    }
}

/// Reads a line from the terminal without echoing it. Ctrl-C cancels
/// `cancel` rather than killing the process, so the prompt gives up on it,
/// and the terminal's echo is put back either way.
pub async fn read_secret(cancel: CancellationToken) -> Result<String> {
    let _echo = EchoOff::new().map_err(|e| err!("cannot turn off the terminal's echo: {e}"))?;
    let read = tokio::task::spawn_blocking(|| {
        let mut line = String::new();
        std::io::stdin().read_line(&mut line).map(|_| line)
    });
    tokio::select! {
        biased;
        _ = cancel.cancelled() => Err(Error::Interrupted),
        r = read => r
            .map_err(|e| err!("cannot read the terminal: {e}"))?
            .map_err(|e| err!("cannot read the terminal: {e}")),
    }
}

/// Turns the terminal's echo off until dropped.
#[cfg(unix)]
struct EchoOff {
    saved: rustix::termios::Termios,
}

#[cfg(unix)]
impl EchoOff {
    fn new() -> std::io::Result<EchoOff> {
        use rustix::termios::{InputModes, LocalModes, OptionalActions, tcgetattr, tcsetattr};
        use std::os::fd::AsFd;
        let stdin = std::io::stdin();
        let saved = tcgetattr(stdin.as_fd())?;
        let mut t = saved.clone();
        // As Go's term.ReadPassword: no echo, still line by line, Ctrl-C
        // still a signal, Enter still a newline.
        t.local_modes.remove(LocalModes::ECHO);
        t.local_modes.insert(LocalModes::ICANON | LocalModes::ISIG);
        t.input_modes.insert(InputModes::ICRNL);
        tcsetattr(stdin.as_fd(), OptionalActions::Now, &t)?;
        Ok(EchoOff { saved })
    }
}

#[cfg(unix)]
impl Drop for EchoOff {
    fn drop(&mut self) {
        use rustix::termios::{OptionalActions, tcsetattr};
        use std::os::fd::AsFd;
        let _ = tcsetattr(std::io::stdin().as_fd(), OptionalActions::Now, &self.saved);
    }
}

#[cfg(windows)]
struct EchoOff {
    handle: windows_sys::Win32::Foundation::HANDLE,
    saved: u32,
}

#[cfg(windows)]
impl EchoOff {
    fn new() -> std::io::Result<EchoOff> {
        use windows_sys::Win32::System::Console::{
            ENABLE_ECHO_INPUT, ENABLE_LINE_INPUT, ENABLE_PROCESSED_INPUT, GetConsoleMode,
            GetStdHandle, STD_INPUT_HANDLE, SetConsoleMode,
        };
        // SAFETY: plain Win32 calls on the process's own standard input
        // handle, with a valid pointer to a local for the mode.
        unsafe {
            let handle = GetStdHandle(STD_INPUT_HANDLE);
            let mut saved = 0u32;
            if GetConsoleMode(handle, &mut saved) == 0 {
                return Err(std::io::Error::last_os_error());
            }
            let mode = (saved & !ENABLE_ECHO_INPUT) | ENABLE_PROCESSED_INPUT | ENABLE_LINE_INPUT;
            if SetConsoleMode(handle, mode) == 0 {
                return Err(std::io::Error::last_os_error());
            }
            Ok(EchoOff { handle, saved })
        }
    }
}

#[cfg(windows)]
impl Drop for EchoOff {
    fn drop(&mut self) {
        // SAFETY: restores the mode read from the same handle in new().
        unsafe {
            windows_sys::Win32::System::Console::SetConsoleMode(self.handle, self.saved);
        }
    }
}
