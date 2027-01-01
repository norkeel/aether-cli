//! The CLI's error type.

use std::fmt;

use crate::models::ValidationError;

/// An error a command ends with: printed as `Error: <message>`, exit code 1.
#[derive(Debug)]
pub enum Error {
    /// An API error response.
    Api(ApiError),
    /// Ctrl-C: the request in flight, a wait or a prompt was given up.
    Interrupted,
    /// An answer longer than the most the caller reads, in bytes.
    TooLarge(usize),
    Msg(String),
}

pub type Result<T> = std::result::Result<T, Error>;

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Api(e) => e.fmt(f),
            Error::Interrupted => f.write_str("interrupted"),
            Error::TooLarge(n) => write!(f, "the API's answer is larger than {n} bytes"),
            Error::Msg(m) => f.write_str(m),
        }
    }
}

impl std::error::Error for Error {}

impl From<String> for Error {
    fn from(s: String) -> Self {
        Error::Msg(s)
    }
}

impl From<&str> for Error {
    fn from(s: &str) -> Self {
        Error::Msg(s.to_string())
    }
}

impl From<ApiError> for Error {
    fn from(e: ApiError) -> Self {
        Error::Api(e)
    }
}

impl Error {
    /// Whether this is an API error response with this status.
    pub fn is_status(&self, status: u16) -> bool {
        matches!(self, Error::Api(e) if e.status == status)
    }

    /// Whether this is an API 404.
    pub fn is_not_found(&self) -> bool {
        self.is_status(404)
    }

    /// Whether the API could not read from Kubernetes (502), or a backend or
    /// gateway did not answer (503, 504): a wait asks again.
    pub fn is_unavailable(&self) -> bool {
        self.is_status(502) || self.is_status(503) || self.is_status(504)
    }
}

/// Builds an [`Error::Msg`] with `format!` syntax.
#[macro_export]
macro_rules! err {
    ($($t:tt)*) => { $crate::error::Error::Msg(format!($($t)*)) };
}

/// An API error response.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct ApiError {
    pub status: u16,
    pub code: String,
    pub message: String,
    pub fields: Vec<ValidationError>,
    pub request_id: String,
}

impl fmt::Display for ApiError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let msg = if self.message.is_empty() {
            status_text(self.status)
        } else {
            &self.message
        };
        f.write_str(msg)?;
        if self.code.is_empty() {
            write!(f, " (HTTP {})", self.status)?;
        } else {
            write!(f, " ({} {})", self.status, self.code)?;
        }
        for v in &self.fields {
            write!(f, "\n  {}: {}", v.field, v.message)?;
        }
        if !self.request_id.is_empty() {
            write!(f, "\n  request id: {}", self.request_id)?;
        }
        match self.status {
            401 => f.write_str(
                "\n  The API token is missing, expired or revoked: check NORKEEL_API_TOKEN if it is set, or sign in with `norkeel auth login`.",
            ),
            403 => f.write_str("\n  The token's role does not allow this, or it belongs to another organization."),
            _ => Ok(()),
        }
    }
}

fn status_text(status: u16) -> &'static str {
    reqwest::StatusCode::from_u16(status)
        .ok()
        .and_then(|s| s.canonical_reason())
        .unwrap_or("")
}
