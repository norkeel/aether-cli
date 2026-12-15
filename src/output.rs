//! Prints results as a table, JSON or YAML.

use std::io::Write;

use serde_json::Value;

/// The values `--output` accepts.
pub const FORMATS: &[&str] = &["table", "json", "yaml"];

/// A header plus rows, printed for the table format.
#[derive(Debug, Default, Clone, PartialEq)]
pub struct Table {
    pub header: Vec<String>,
    pub rows: Vec<Vec<String>>,
}

impl Table {
    pub fn new(header: &[&str]) -> Table {
        Table {
            header: header.iter().map(|s| s.to_string()).collect(),
            rows: Vec::new(),
        }
    }

    pub fn row(&mut self, cells: Vec<String>) {
        self.rows.push(cells);
    }
}

/// Writes `data` in format `f`: for "table" the table, for "json" and "yaml"
/// the data (the API's own objects, so scripts see every field).
pub fn print(w: &mut dyn Write, f: &str, data: &Value, table: &Table) -> std::io::Result<()> {
    match f {
        "json" => {
            serde_json::to_writer_pretty(&mut *w, data)?;
            w.write_all(b"\n")
        }
        "yaml" => {
            let s = serde_norway::to_string(data).map_err(std::io::Error::other)?;
            w.write_all(s.as_bytes())
        }
        _ => {
            let mut lines = vec![table.header.clone()];
            lines.extend(table.rows.iter().cloned());
            columns(w, &lines, 3)
        }
    }
}

/// Prints label/value pairs, one per line, for a single object.
pub fn fields(w: &mut dyn Write, pairs: &[(String, String)]) -> std::io::Result<()> {
    let lines: Vec<Vec<String>> = pairs
        .iter()
        .map(|(k, v)| vec![format!("{k}:"), v.clone()])
        .collect();
    columns(w, &lines, 2)
}

/// Aligns cells in columns, each as wide as its widest cell plus `padding`
/// spaces; the last cell of a line is not padded. A column's width counts
/// characters, not bytes.
fn columns(w: &mut dyn Write, lines: &[Vec<String>], padding: usize) -> std::io::Result<()> {
    let mut widths: Vec<usize> = Vec::new();
    for line in lines {
        // The last cell does not count towards its column's width.
        for (i, cell) in line.iter().enumerate().take(line.len().saturating_sub(1)) {
            let n = cell.chars().count();
            if widths.len() <= i {
                widths.push(0);
            }
            widths[i] = widths[i].max(n);
        }
    }
    for line in lines {
        let mut out = String::new();
        for (i, cell) in line.iter().enumerate() {
            out.push_str(cell);
            if i + 1 < line.len() {
                let pad = widths[i] - cell.chars().count() + padding;
                out.extend(std::iter::repeat_n(' ', pad));
            }
        }
        out.push('\n');
        w.write_all(out.as_bytes())?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn print_to(f: &str, data: &Value, table: &Table) -> String {
        let mut b = Vec::new();
        print(&mut b, f, data, table).unwrap();
        String::from_utf8(b).unwrap()
    }

    #[test]
    fn table() {
        let mut t = Table::new(&["ID", "NAME"]);
        t.row(vec!["1".into(), "web".into()]);
        t.row(vec!["22".into(), "database".into()]);
        assert_eq!(
            print_to("table", &json!([{"id": "ignored"}]), &t),
            "ID   NAME\n1    web\n22   database\n"
        );
        assert_eq!(
            print_to("table", &Value::Null, &Table::new(&["ID"])),
            "ID\n"
        );
        // Widths count characters, not bytes.
        let mut t = Table::new(&["A", "B"]);
        t.row(vec!["é".into(), "x".into()]);
        assert_eq!(print_to("table", &Value::Null, &t), "A   B\né   x\n");
    }

    #[test]
    fn json_uses_the_data() {
        let data = json!([{"id": "a", "created_at": "now"}]);
        let want = "[\n  {\n    \"id\": \"a\",\n    \"created_at\": \"now\"\n  }\n]\n";
        assert_eq!(print_to("json", &data, &Table::new(&["X"])), want);
    }

    #[test]
    fn yaml_keeps_api_field_names_and_order() {
        let data = json!({"id": "a", "created_at": "now", "note": "hi"});
        assert_eq!(
            print_to("yaml", &data, &Table::default()),
            "id: a\ncreated_at: now\nnote: hi\n"
        );
        let list = print_to(
            "yaml",
            &json!([{"id": "a", "created_at": ""}, {"id": "b"}]),
            &Table::default(),
        );
        assert!(list.starts_with("- id: a\n  created_at: ''\n"), "{list:?}");
    }

    #[test]
    fn fields_align() {
        let mut b = Vec::new();
        fields(
            &mut b,
            &[
                ("ID".into(), "1".into()),
                ("Status message".into(), "ok".into()),
            ],
        )
        .unwrap();
        assert_eq!(
            String::from_utf8(b).unwrap(),
            "ID:              1\nStatus message:  ok\n"
        );
    }
}
