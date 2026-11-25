//! Which formula and rollup values are stored (spec 5.2, step 8), and what a stored value
//! depends on besides the data of its rows. [`storage`] is the one rule: the stored values of a
//! property are current while its [`Stored::fingerprint`] is unchanged and no row is dirty.
//!
//! - A value is stored only when it is the same for every reader at every time: no clock, no
//!   time zone, no member names, and related pages that every reader of the database can read.
//! - The fingerprint covers the config that every value follows: the property's own config,
//!   each property it reads (type and config), the relation and the rolled-up property of a
//!   rollup, and [`COMPUTE_VERSION`]. The job `docs.computed_values` bumps the property's epoch
//!   when it changes; until the job has stored every row again, a read that computes another
//!   fingerprint than the stored one does not use the stored values.
//! - [`Stored::sources`] are the relations whose links and linked rows feed the value: a change
//!   of a linked row marks the rows that link to it dirty.

use std::collections::HashMap;

use orbit_platform::Id;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

use super::formula::{self, FormulaType, MAX_FORMULAS};
use super::{Property, PropertyKind, RollupFunction};

/// The version of the computation itself: a release that changes what a formula or rollup
/// returns bumps it, so every stored value is computed again.
pub(super) const COMPUTE_VERSION: i64 = 1;

/// A database that a relation of the database links to.
#[derive(Clone, Debug)]
pub(super) struct Target {
    pub properties: Vec<Property>,
    /// Every reader can read every row of it: a teamspace database. A relation cell lists the
    /// linked pages its reader can read (`relations::links`: a teamspace page, or the reader's
    /// own private page), so only then is the value the same for every reader.
    pub open: bool,
}

#[derive(Clone, Debug, PartialEq)]
pub(super) enum Storage {
    Stored(Stored),
    NotStored(&'static str),
}

#[derive(Clone, Debug, PartialEq)]
pub(super) struct Stored {
    pub fingerprint: String,
    /// Sorted and without duplicates.
    pub sources: Vec<Source>,
    pub form: Form,
}

/// The `page_relations` rows of a relation as one property sees them: `side` is the column that
/// holds the property's own row.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub(super) struct Source {
    pub relation_key: Id,
    pub side: Side,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub(super) enum Side {
    /// `page_id` (a primary relation).
    Page,
    /// `related_page_id` (the synced property of a two-way pair).
    Related,
}

impl Side {
    pub(super) const fn flag(self) -> i64 {
        match self {
            Self::Page => 0,
            Self::Related => 1,
        }
    }
}

/// How the memory engine reads a computed value (`query::class_of` and `query::cell_of`), and so
/// which stored kind the SQL engine treats it as.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Form {
    Number,
    Checkbox,
    /// A text; a formula list of texts, numbers or booleans reads as its items' text.
    Text,
    Date,
    /// A rollup's `show_original` or `show_unique`: filters and sorts read the items joined
    /// with ", ", and calculations count the items.
    TextList,
}

/// The [`Form`] of a formula or rollup by its result type; `None` for another kind or a
/// result that reads as people or pages.
pub(super) fn form(kind: &PropertyKind) -> Option<Form> {
    use RollupFunction as F;
    match kind {
        PropertyKind::Formula(config) => match &config.result_type {
            FormulaType::Number => Some(Form::Number),
            FormulaType::Boolean => Some(Form::Checkbox),
            FormulaType::Date => Some(Form::Date),
            FormulaType::Person | FormulaType::Page => None,
            FormulaType::List(item)
                if matches!(**item, FormulaType::Person | FormulaType::Page) =>
            {
                None
            }
            FormulaType::Text | FormulaType::Unknown | FormulaType::List(_) => Some(Form::Text),
        },
        PropertyKind::Rollup(config) => Some(match config.function {
            F::ShowOriginal | F::ShowUnique => Form::TextList,
            F::EarliestDate | F::LatestDate | F::DateRange => Form::Date,
            _ => Form::Number,
        }),
        _ => None,
    }
}

/// Whether the values of `property` (a formula or rollup of the database whose properties are
/// `properties`) are stored, and what they depend on. `targets` holds every database the
/// relations of `properties` link to.
pub(super) fn storage(
    property: &Property,
    properties: &[Property],
    targets: &HashMap<Id, Target>,
) -> Storage {
    match &property.kind {
        PropertyKind::Formula(_) => formula_storage(property, properties, targets),
        PropertyKind::Rollup(_) => rollup_storage(property, properties, targets),
        _ => Storage::NotStored("not a formula or rollup"),
    }
}

/// What a value reads of a property: its kind and config. Not its name: `prop("…")` holds ids.
fn describe(property: &Property) -> Value {
    json!([
        property.id.to_string(),
        property.kind.property_type().as_str(),
        property.kind.config_json(),
    ])
}

fn fingerprint(input: &Value) -> String {
    let digest = Sha256::digest(json!([COMPUTE_VERSION, input]).to_string().as_bytes());
    digest.iter().map(|byte| format!("{byte:02x}")).collect()
}

/// The relation `relation_id` of `properties` as a source, with its target; `Err` when it is
/// no relation or some reader cannot read every row it can link to.
fn relation_source<'a>(
    relation_id: Id,
    properties: &'a [Property],
    targets: &'a HashMap<Id, Target>,
) -> Result<(&'a Property, Source, &'a Target), &'static str> {
    let relation = properties
        .iter()
        .find(|candidate| candidate.id == relation_id)
        .ok_or("the relation is gone")?;
    let PropertyKind::Relation(config) = &relation.kind else {
        return Err("the relation is gone");
    };
    let target = targets
        .get(&config.database_id)
        .ok_or("the related database is gone")?;
    if !target.open {
        return Err("related pages that some readers cannot read");
    }
    let source = if config.primary {
        Source {
            relation_key: relation.id,
            side: Side::Page,
        }
    } else {
        Source {
            relation_key: config.synced_property_id.ok_or("the relation is gone")?,
            side: Side::Related,
        }
    };
    Ok((relation, source, target))
}

fn rollup_storage(
    property: &Property,
    properties: &[Property],
    targets: &HashMap<Id, Target>,
) -> Storage {
    let PropertyKind::Rollup(config) = &property.kind else {
        return Storage::NotStored("not a rollup");
    };
    let (relation, source, target) =
        match relation_source(config.relation_property_id, properties, targets) {
            Ok(found) => found,
            Err(reason) => return Storage::NotStored(reason),
        };
    let Some(rolled) = target
        .properties
        .iter()
        .find(|candidate| candidate.id == config.target_property_id)
    else {
        return Storage::NotStored("the rolled-up property is gone");
    };
    match rolled.kind {
        PropertyKind::Person | PropertyKind::CreatedBy | PropertyKind::LastEditedBy => {
            return Storage::NotStored("rolls up member names, which can change");
        }
        PropertyKind::Relation(_) => {
            return Storage::NotStored("rolls up the titles of pages one level further");
        }
        PropertyKind::Rollup(_) | PropertyKind::Formula(_) => {
            return Storage::NotStored("rolls up a computed value");
        }
        // Every edit of a related page would mark the rows that link to it.
        PropertyKind::LastEditedTime => {
            return Storage::NotStored("rolls up the last edited time, which every edit changes");
        }
        _ => {}
    }
    let Some(form) = form(&property.kind) else {
        return Storage::NotStored("not a rollup");
    };
    Storage::Stored(Stored {
        fingerprint: fingerprint(&json!({
            "rollup": describe(property),
            "relation": describe(relation),
            "target": describe(rolled),
        })),
        sources: vec![source],
        form,
    })
}

fn formula_storage(
    property: &Property,
    properties: &[Property],
    targets: &HashMap<Id, Target>,
) -> Storage {
    let form = match form(&property.kind) {
        Some(Form::Date) => return Storage::NotStored("a date result depends on the time zone"),
        Some(form) => form,
        None => return Storage::NotStored("a person or page result"),
    };
    let Some(index) = properties
        .iter()
        .position(|candidate| candidate.id == property.id)
    else {
        return Storage::NotStored("the formula is gone");
    };
    let Some(reads) = formula::reads(properties, index) else {
        return Storage::NotStored("not a formula");
    };
    if reads.dates {
        return Storage::NotStored("calls now(), today() or a date function");
    }
    let rank = |at: usize| {
        properties[..at]
            .iter()
            .filter(|other| matches!(other.kind, PropertyKind::Formula(_)))
            .count()
            < MAX_FORMULAS
    };
    let mut sources = Vec::new();
    let mut inputs = Vec::new();
    for at in reads.properties.iter().copied().chain([index]) {
        let read = &properties[at];
        match &read.kind {
            PropertyKind::Person | PropertyKind::CreatedBy | PropertyKind::LastEditedBy => {
                return Storage::NotStored("reads people, whose names can change");
            }
            PropertyKind::Date(_) | PropertyKind::CreatedTime | PropertyKind::LastEditedTime => {
                return Storage::NotStored("reads a date, which depends on the time zone");
            }
            PropertyKind::Relation(_) => match relation_source(read.id, properties, targets) {
                Ok((_, source, _)) => sources.push(source),
                Err(reason) => return Storage::NotStored(reason),
            },
            PropertyKind::Rollup(_) => match rollup_storage(read, properties, targets) {
                Storage::Stored(rollup) if rollup.form == Form::Date => {
                    return Storage::NotStored("reads a date, which depends on the time zone");
                }
                Storage::Stored(rollup) => {
                    sources.extend(rollup.sources);
                    inputs.push(json!(rollup.fingerprint));
                }
                Storage::NotStored(reason) => return Storage::NotStored(reason),
            },
            PropertyKind::Formula(_) => inputs.push(json!(rank(at))),
            _ => {}
        }
        inputs.push(describe(read));
    }
    // An error names properties and depends on the order of the formulas: any change of the
    // database's properties can change it.
    let schema: Vec<Value> = if reads.failed {
        properties
            .iter()
            .map(|property| json!([describe(property), property.name, property.position]))
            .collect()
    } else {
        Vec::new()
    };
    sources.sort_unstable();
    sources.dedup();
    Storage::Stored(Stored {
        fingerprint: fingerprint(&json!({ "formula": inputs, "schema": schema })),
        sources,
        form,
    })
}

#[cfg(test)]
mod tests {
    use super::super::formula::FormulaConfig;
    use super::super::{
        DateConfig, NumberConfig, RelationConfig, RelationLimit, RollupConfig, SelectOption,
    };
    use super::*;

    fn property(name: &str, kind: PropertyKind) -> Property {
        Property {
            id: Id::new_v7(),
            name: name.to_owned(),
            kind,
            position: 0,
        }
    }

    fn formula(name: &str, expression: &str, result_type: FormulaType) -> Property {
        property(
            name,
            PropertyKind::Formula(FormulaConfig {
                expression: expression.to_owned(),
                result_type,
            }),
        )
    }

    fn relation(name: &str, database_id: Id) -> Property {
        property(
            name,
            PropertyKind::Relation(RelationConfig {
                database_id,
                limit: RelationLimit::None,
                synced_property_id: None,
                primary: true,
                two_way: None,
            }),
        )
    }

    fn rollup(
        name: &str,
        relation: &Property,
        target: &Property,
        function: RollupFunction,
    ) -> Property {
        property(
            name,
            PropertyKind::Rollup(RollupConfig {
                relation_property_id: relation.id,
                target_property_id: target.id,
                function,
            }),
        )
    }

    fn number() -> PropertyKind {
        PropertyKind::Number(NumberConfig::default())
    }

    fn stored(storage: &Storage) -> &Stored {
        match storage {
            Storage::Stored(stored) => stored,
            Storage::NotStored(reason) => panic!("not stored: {reason}"),
        }
    }

    struct Bench {
        properties: Vec<Property>,
        targets: HashMap<Id, Target>,
        target: Id,
    }

    /// A database with a number, a select, a date, a person and a relation to a target
    /// database with an amount and a person.
    fn bench(open: bool) -> Bench {
        let target = Id::new_v7();
        let target_properties = vec![
            property("Name", PropertyKind::Title),
            property("Amount", number()),
            property("Owner", PropertyKind::Person),
        ];
        let properties = vec![
            property("Title", PropertyKind::Title),
            property("N", number()),
            property(
                "S",
                PropertyKind::Select(vec![SelectOption {
                    id: "a".into(),
                    name: "Alpha".into(),
                    color: Default::default(),
                }]),
            ),
            property("D", PropertyKind::Date(DateConfig::default())),
            property("P", PropertyKind::Person),
            relation("Orders", target),
        ];
        let targets = HashMap::from([(
            target,
            Target {
                properties: target_properties,
                open,
            },
        )]);
        Bench {
            properties,
            targets,
            target,
        }
    }

    impl Bench {
        fn add(&mut self, property: Property) -> Property {
            self.properties.push(property.clone());
            property
        }

        fn get(&self, name: &str) -> Property {
            self.properties
                .iter()
                .find(|property| property.name == name)
                .cloned()
                .unwrap()
        }

        fn target_property(&self, name: &str) -> Property {
            self.targets[&self.target]
                .properties
                .iter()
                .find(|property| property.name == name)
                .cloned()
                .unwrap()
        }

        fn storage(&self, property: &Property) -> Storage {
            storage(property, &self.properties, &self.targets)
        }
    }

    #[test]
    fn volatile_and_time_zone_formulas_are_not_stored() {
        let mut bench = bench(true);
        for (expression, result) in [
            ("now()", FormulaType::Date),
            ("today()", FormulaType::Date),
            ("format(now())", FormulaType::Text),
            ("dateBetween(now(), now(), \"days\")", FormulaType::Number),
            ("year(parseDate(\"2026-01-01\"))", FormulaType::Number),
            ("hour(fromTimestamp(0))", FormulaType::Number),
            ("prop(\"D\")", FormulaType::Date),
            ("format(prop(\"D\"))", FormulaType::Text),
            ("empty(prop(\"D\"))", FormulaType::Boolean),
        ] {
            let formula = bench.add(formula("F", expression, result));
            assert!(
                matches!(bench.storage(&formula), Storage::NotStored(_)),
                "{expression} is not stored"
            );
            bench.properties.pop();
        }
    }

    #[test]
    fn reader_dependent_formulas_and_rollups_are_not_stored() {
        let mut bench = bench(true);
        let person = bench.add(formula("F", "format(prop(\"P\"))", FormulaType::Text));
        assert_eq!(
            bench.storage(&person),
            Storage::NotStored("reads people, whose names can change")
        );
        let owner = bench.target_property("Owner");
        let orders = bench.get("Orders");
        let owners = bench.add(rollup(
            "Owners",
            &orders,
            &owner,
            RollupFunction::ShowOriginal,
        ));
        assert_eq!(
            bench.storage(&owners),
            Storage::NotStored("rolls up member names, which can change")
        );
        let closed = self::bench(false);
        let orders = closed.get("Orders");
        let amount = closed.target_property("Amount");
        let mut closed = closed;
        let total = closed.add(rollup("Total", &orders, &amount, RollupFunction::Sum));
        let titles = closed.add(formula(
            "T",
            "prop(\"Orders\").length()",
            FormulaType::Number,
        ));
        for property in [&total, &titles] {
            assert_eq!(
                closed.storage(property),
                Storage::NotStored("related pages that some readers cannot read")
            );
        }
    }

    #[test]
    fn a_formula_depends_on_what_it_reads_and_nothing_else() {
        let mut bench = bench(true);
        let double = bench.add(formula("Double", "prop(\"N\") * 2", FormulaType::Number));
        let label = bench.add(formula(
            "Label",
            "if(prop(\"Double\") > 4, prop(\"S\"), \"small\")",
            FormulaType::Text,
        ));
        let before = stored(&bench.storage(&label)).clone();
        assert_eq!(before.form, Form::Text);
        assert!(before.sources.is_empty(), "reads no relation");

        // A property it does not read: same fingerprint.
        bench.add(property("Other", PropertyKind::Text));
        assert_eq!(stored(&bench.storage(&label)), &before);
        let at = bench
            .properties
            .iter()
            .position(|p| p.name == "Title")
            .unwrap();
        bench.properties[at].name = "Renamed title".into();
        assert_eq!(stored(&bench.storage(&label)), &before);

        // An option rename of the select it reads, the expression of a formula it reads, the
        // type of the number that formula reads: each changes it.
        let changes: [fn(&mut Vec<Property>); 3] = [
            |properties| {
                let at = properties.iter().position(|p| p.name == "S").unwrap();
                if let PropertyKind::Select(options) = &mut properties[at].kind {
                    options[0].name = "Renamed".into();
                }
            },
            |properties| {
                let at = properties.iter().position(|p| p.name == "Double").unwrap();
                properties[at].kind = PropertyKind::Formula(FormulaConfig {
                    expression: "prop(\"N\") * 3".into(),
                    result_type: FormulaType::Number,
                });
            },
            |properties| {
                let at = properties.iter().position(|p| p.name == "N").unwrap();
                properties[at].kind = PropertyKind::Text;
            },
        ];
        for change in changes {
            let mut changed = bench.properties.clone();
            change(&mut changed);
            let label = changed.iter().find(|p| p.id == label.id).unwrap();
            match storage(label, &changed, &bench.targets) {
                Storage::Stored(after) => assert_ne!(after.fingerprint, before.fingerprint),
                Storage::NotStored(_) => {}
            }
        }
        // Deleting the number it reads through "Double" changes it too.
        let mut changed = bench.properties.clone();
        changed.retain(|p| p.name != "N");
        assert_ne!(
            stored(&storage(&label, &changed, &bench.targets)).fingerprint,
            before.fingerprint
        );
        let _ = double;
    }

    #[test]
    fn a_rollup_depends_on_its_relation_and_rolled_up_property() {
        let mut bench = bench(true);
        let orders = bench.get("Orders");
        let amount = bench.target_property("Amount");
        let total = bench.add(rollup("Total", &orders, &amount, RollupFunction::Sum));
        let plus = bench.add(formula(
            "Plus",
            "prop(\"Total\") + prop(\"N\")",
            FormulaType::Number,
        ));
        let before = stored(&bench.storage(&total)).clone();
        let source = Source {
            relation_key: orders.id,
            side: Side::Page,
        };
        assert_eq!(before.sources, vec![source]);
        assert_eq!(before.form, Form::Number);
        let plus_before = stored(&bench.storage(&plus)).clone();
        assert_eq!(plus_before.sources, vec![source], "a formula over a rollup");

        // The rolled-up property's type, a unique-id prefix and the like: its config.
        let target = bench.target;
        let at = bench.targets[&target]
            .properties
            .iter()
            .position(|p| p.id == amount.id)
            .unwrap();
        bench.targets.get_mut(&target).unwrap().properties[at].kind = PropertyKind::Text;
        let after = stored(&bench.storage(&total)).clone();
        assert_ne!(after.fingerprint, before.fingerprint);
        assert_ne!(
            stored(&bench.storage(&plus)).fingerprint,
            plus_before.fingerprint,
            "the formula follows the rollup"
        );

        let shown = bench.add(rollup(
            "Names",
            &orders,
            &bench.target_property("Name"),
            RollupFunction::ShowUnique,
        ));
        assert_eq!(stored(&bench.storage(&shown)).form, Form::TextList);
        bench.targets.get_mut(&target).unwrap().properties.clear();
        assert_eq!(
            bench.storage(&shown),
            Storage::NotStored("the rolled-up property is gone")
        );
    }

    #[test]
    fn a_synced_relation_reads_its_links_from_the_other_side() {
        let mut bench = bench(true);
        let primary = Id::new_v7();
        let mut synced = relation("Back", bench.target);
        if let PropertyKind::Relation(config) = &mut synced.kind {
            config.primary = false;
            config.synced_property_id = Some(primary);
        }
        bench.add(synced);
        let count = bench.add(formula("C", "prop(\"Back\").length()", FormulaType::Number));
        assert_eq!(
            stored(&bench.storage(&count)).sources,
            vec![Source {
                relation_key: primary,
                side: Side::Related
            }]
        );
    }

    #[test]
    fn a_failed_formula_follows_every_property() {
        let mut bench = bench(true);
        let broken = bench.add(formula("B", "prop(\"Missing\") + 1", FormulaType::Number));
        let before = stored(&bench.storage(&broken)).clone();
        bench.add(property("Missing", number()));
        assert_ne!(
            stored(&bench.storage(&broken)).fingerprint,
            before.fingerprint
        );
    }
}
