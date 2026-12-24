# UniRate

[UniRate API](https://unirateapi.com/) serves current exchange rates for fiat currencies,
precious metals and crypto assets (close to 900 codes in all), and the standard VAT rates of the
EU member states.

ingestr uses only the endpoints of the free tier, so a free API key is enough. Use this source
when you need a daily snapshot of rates against one base currency in your warehouse, for example
to convert order amounts or to report in a single currency. For ECB reference rates with
history, [Frankfurter](./frankfurter.md) is the simpler choice.

> [!NOTE]
> The rates endpoint returns the **current** rates and has no date filter, so this source cannot
> backfill history. Each `exchange_rates` row is stamped with the UTC date of the run; schedule
> it daily and each run replaces the rows for that date, which builds up one snapshot per day.

## URI format

```plaintext
unirate://?api_key=<api_key>
```

URI parameters:

- `api_key` (required): your UniRate API key. Get a free one at
  [unirateapi.com](https://unirateapi.com/).

## Tables

| Table | PK | Inc Key | Inc Strategy | Details |
|---|---|---|---|---|
| `currencies` | `code` | – | replace | Every currency code the API supports. |
| `exchange_rates:<base>` | `date`, `base`, `quote` | `date` | delete+insert | Current rates of one base currency, e.g. `exchange_rates:EUR`. Without `:<base>` the base is USD. |
| `vat_rates` | `country_code` | – | replace | Standard VAT rate per EU member state, with the date the table was last updated. |

Each row of `exchange_rates` reads as "1 `base` = `rate` `quote`" on `date`.

Load each base currency into its own destination table: a run replaces every row with the same
`date`, so bases sharing a table would overwrite each other's rates.

`exchange_rates` ignores `--interval-start` and `--interval-end`: the API always returns the
current rates, so each run replaces only the rows of the run date.

## Example

Load today's EUR rates and the EU VAT rates into DuckDB:

```bash
ingestr ingest \
  --source-uri 'unirate://?api_key=YOUR_KEY' \
  --source-table 'exchange_rates:EUR' \
  --dest-uri 'duckdb:///rates.duckdb' \
  --dest-table 'main.eur_rates'

ingestr ingest \
  --source-uri 'unirate://?api_key=YOUR_KEY' \
  --source-table 'vat_rates' \
  --dest-uri 'duckdb:///rates.duckdb' \
  --dest-table 'main.vat_rates'
```

An invalid key fails with HTTP 401. Historical rates and other paid endpoints are not part of
this source.
