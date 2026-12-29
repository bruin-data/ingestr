# Redshift
Redshift is a fully managed, petabyte-scale data warehouse service in the cloud.

ingestr supports Redshift as both a source and destination.

## URI format
The URI format for Redshift is as follows:

```plaintext
redshift://user:password@host:port/dbname?sslmode=require
```

URI parameters:
- `username`: the user name to connect to the database
- `password`: the password for the user
- `host`: the host address of the database server
- `port`: the port number the database server is listening on, the default is 5439
- `database`: the name of the database to connect to
- `sslmode`: optional, the SSL mode to use when connecting to the database

The same URI structure can be used both for sources and destinations. You can read more about SQLAlchemy's Redshift dialect [here](https://aws.amazon.com/blogs/big-data/use-the-amazon-redshift-sqlalchemy-dialect-to-interact-with-amazon-redshift/).

## Numeric columns

`query:` reads keep the declared precision and scale of `numeric(p,s)` columns, and a `--columns` type for a numeric column is applied while reading. The [PostgreSQL rules](/supported-sources/postgres#numeric-columns) for values that need rounding or cannot be stored apply to `query:` reads as well.

## Destination notes

- **Sessions run in UTC.** ingestr sets `timezone` to `UTC` on every destination session, so `CURRENT_DATE` and `GETDATE()` in an `--incremental-predicate` are evaluated in UTC.
- **Identifier length.** Schema and table names longer than 127 bytes are rejected, because Redshift would otherwise truncate them silently.
- **Case of table names.** Table and schema names follow `enable_case_sensitive_identifier`. With the default (`off`), names are folded to lower case as Redshift does, so `Sales.Orders` resolves to `sales.orders`. With it `on`, names are matched exactly.
- **Nested values.** JSON and array columns are created as `SUPER`. JSON, array and struct values written to `SUPER` columns are loaded with `JSON_PARSE`, so they are stored as SUPER objects and arrays, not as strings.
