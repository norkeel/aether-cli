//! Durations as Go writes and reads them ("30m", "1h30m", "1.5s"), so
//! `--timeout` takes the same values it did before, and messages show them
//! the same way.

use std::fmt;
use std::time::Duration;

/// A signed duration in nanoseconds: `--timeout` accepts a negative value, to
/// refuse it with a clear message.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct GoDuration(pub i128);

const NS: i128 = 1;
const US: i128 = 1_000;
const MS: i128 = 1_000_000;
const S: i128 = 1_000_000_000;
const M: i128 = 60 * S;
const H: i128 = 60 * M;

impl GoDuration {
    pub fn from_std(d: Duration) -> GoDuration {
        GoDuration(d.as_nanos() as i128)
    }

    /// The duration as a [`Duration`], or `None` when it is not positive.
    pub fn to_std(self) -> Option<Duration> {
        (self.0 > 0).then(|| Duration::from_nanos(u64::try_from(self.0).unwrap_or(u64::MAX)))
    }

    /// Rounded to the nearest millisecond, half away from zero.
    pub fn round_ms(self) -> GoDuration {
        let r = self.0.rem_euclid(MS);
        let down = self.0 - r;
        GoDuration(if r + r < MS { down } else { down + MS })
    }
}

/// Parses a duration the way Go's `time.ParseDuration` does: a sequence of
/// decimal numbers, each with a unit (ns, us, µs, ms, s, m, h), with an
/// optional sign; "0" alone needs no unit.
pub fn parse(s: &str) -> Result<GoDuration, String> {
    let invalid = || format!("time: invalid duration {s:?}");
    let (neg, mut rest) = match s.as_bytes().first() {
        Some(b'-') => (true, &s[1..]),
        Some(b'+') => (false, &s[1..]),
        _ => (false, s),
    };
    if rest == "0" {
        return Ok(GoDuration(0));
    }
    if rest.is_empty() {
        return Err(invalid());
    }
    let mut total: i128 = 0;
    while !rest.is_empty() {
        let int_end = rest
            .find(|c: char| !c.is_ascii_digit())
            .unwrap_or(rest.len());
        let (int, after) = rest.split_at(int_end);
        let (frac, after) = match after.strip_prefix('.') {
            Some(a) => {
                let e = a.find(|c: char| !c.is_ascii_digit()).unwrap_or(a.len());
                a.split_at(e)
            }
            None => ("", after),
        };
        if int.is_empty() && frac.is_empty() {
            return Err(invalid());
        }
        let unit_end = after
            .find(|c: char| c == '.' || c.is_ascii_digit())
            .unwrap_or(after.len());
        let (unit, after) = after.split_at(unit_end);
        let scale = match unit {
            "ns" => NS,
            "us" | "µs" | "μs" => US,
            "ms" => MS,
            "s" => S,
            "m" => M,
            "h" => H,
            "" => return Err(format!("time: missing unit in duration {s:?}")),
            u => return Err(format!("time: unknown unit {u:?} in duration {s:?}")),
        };
        let whole: i128 = if int.is_empty() {
            0
        } else {
            int.parse().map_err(|_| invalid())?
        };
        let mut v = whole.checked_mul(scale).ok_or_else(invalid)?;
        let mut f = scale;
        for d in frac.bytes() {
            f /= 10;
            if f == 0 {
                break;
            }
            v += i128::from(d - b'0') * f;
        }
        total = total.checked_add(v).ok_or_else(invalid)?;
        if total > i128::from(i64::MAX) {
            return Err(invalid());
        }
        rest = after;
    }
    Ok(GoDuration(if neg { -total } else { total }))
}

impl fmt::Display for GoDuration {
    /// As Go's `Duration.String`: "30m0s", "1h0m0s", "1.5s", "250ms", "0s".
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let neg = self.0 < 0;
        let u = self.0.unsigned_abs();
        if u == 0 {
            return f.write_str("0s");
        }
        let mut out = String::new();
        if u < S as u128 {
            let (unit, scale) = if u < US as u128 {
                ("ns", 1)
            } else if u < MS as u128 {
                ("µs", US as u128)
            } else {
                ("ms", MS as u128)
            };
            out.push_str(&frac(u, scale));
            out.push_str(unit);
        } else {
            let h = u / H as u128;
            let m = (u / M as u128) % 60;
            let secs = u % M as u128;
            if h > 0 {
                out.push_str(&format!("{h}h"));
            }
            if h > 0 || m > 0 {
                out.push_str(&format!("{m}m"));
            }
            out.push_str(&frac(secs, S as u128));
            out.push('s');
        }
        if neg {
            out.insert(0, '-');
        }
        f.write_str(&out)
    }
}

/// `v / scale` with its fraction, trailing zeros dropped.
fn frac(v: u128, scale: u128) -> String {
    let whole = v / scale;
    let rem = v % scale;
    if rem == 0 {
        return whole.to_string();
    }
    let width = scale.ilog10() as usize;
    let digits = format!("{rem:0width$}");
    format!("{whole}.{}", digits.trim_end_matches('0'))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_and_prints_like_go() {
        for (input, want) in [
            ("30m", "30m0s"),
            ("10s", "10s"),
            ("1h", "1h0m0s"),
            ("1h30m", "1h30m0s"),
            ("1.5s", "1.5s"),
            ("500ms", "500ms"),
            ("1500us", "1.5ms"),
            ("2µs", "2µs"),
            ("7ns", "7ns"),
            ("0", "0s"),
            ("-5s", "-5s"),
            ("+1m", "1m0s"),
            ("12m3.5s", "12m3.5s"),
            (".5s", "500ms"),
        ] {
            assert_eq!(parse(input).unwrap().to_string(), want, "{input}");
        }
    }

    #[test]
    fn refuses_what_go_refuses() {
        for bad in ["", "5", "s", "1x", "-", ".s", "1.2.3s"] {
            assert!(parse(bad).is_err(), "{bad:?} parsed");
        }
        assert_eq!(
            parse("5").unwrap_err(),
            "time: missing unit in duration \"5\""
        );
        assert_eq!(
            parse("1x").unwrap_err(),
            "time: unknown unit \"x\" in duration \"1x\""
        );
    }

    #[test]
    fn rounds_to_milliseconds() {
        assert_eq!(
            GoDuration(12 * M + 3 * S + 400_000).round_ms().to_string(),
            "12m3s"
        );
        assert_eq!(GoDuration(1_500_000).round_ms(), GoDuration(2 * MS));
        assert!(GoDuration(-1).to_std().is_none());
        assert!(GoDuration(0).to_std().is_none());
    }
}
