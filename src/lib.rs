//! The Norkeel command-line tool: clusters, node pools, authorized networks
//! and kubeconfigs, over the Norkeel API.

pub mod api;
pub mod cli;
pub mod config;
pub mod duration;
pub mod error;
pub mod models;
pub mod netlist;
pub mod output;

pub use cli::{Io, VERSION, run};
