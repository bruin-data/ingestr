# SAP Concur

[SAP Concur](https://www.concur.com/) manages travel, expenses, and supplier invoices. ingestr reads data from Concur Invoice: invoices, the purchase orders and goods receipts they're matched to, vendors, and invoice payments.

ingestr supports SAP Concur as a source.

## URI format

The URI format for SAP Concur is as follows:

```plaintext
concur://?client_id=<client_id>&client_secret=<client_secret>&refresh_token=<refresh_token>&geolocation=<geolocation>
```

`sapconcur://` works the same way as `concur://`.

URI parameters:

- `client_id`: the client ID of the app SAP Concur registered for you.
- `client_secret`: the client secret of that app.
- `refresh_token`: a company-level refresh token. ingestr uses it to get a new access token on each run.
- `geolocation` (optional): your Concur data center. Defaults to `us`. One of:
  - `us`, `us2`: North America
  - `emea`, `eu2`: Europe, Middle East, and Africa
  - `apj1`: Asia Pacific and Japan
  - `usg`: US government (CCPS)
  - `glz`: Global Landing Zone
  - `us-impl`, `emea-impl`: implementation (test) environments
- `lang` (optional): the language for `localized_data`, such as `en`, `de`, or `fr`.

Instead of the client credentials and refresh token, you can pass a ready `access_token`. Concur access tokens expire after one hour, so this only suits short tests.

## Setting up an SAP Concur integration

1. Ask your SAP Concur representative to register an app for your company. You'll receive a client ID, a client secret, and your geolocation URL. Its first part is the value for `geolocation`: `https://emea.api.concursolutions.com` means `geolocation=emea`.
2. Generate a company request token with Concur's Company Request Token tool, then exchange it for a refresh token as described in Concur's [company level authentication guide](https://developer.concur.com/api-reference/authentication/company-auth.html). Refresh tokens last 6 months.
3. Make sure the app has the Invoice scopes for the tables you need, such as `INVPMT` for invoices and `INVPO` for purchase orders.

Here's a sample command that copies invoices into a DuckDB database:

```sh
ingestr ingest \
  --source-uri 'concur://?client_id=your-client-id&client_secret=your-client-secret&refresh_token=your-refresh-token&geolocation=us' \
  --source-table 'invoices' \
  --dest-uri duckdb:///concur.duckdb \
  --dest-table 'concur.invoices'
```

## Tables

| Table | PK | Inc Key | Inc Strategy | Details |
| ----- | -- | ------- | ------------ | ------- |
| `invoice_digests` | ID | LastModifiedDate | merge | A summary of each invoice: amount, vendor, approval and payment status, and dates. Deleted invoices are kept with `IsDeleted` set. |
| `invoices` | ID | LastModifiedDate | merge | The full invoice, with line items and allocations as JSON columns. |
| `purchase_orders` | ID | – | replace | Purchase orders referenced by any invoice. |
| `purchase_order_receipts` | PurchaseOrderNumber, LineItemExternalID, GoodsReceiptNumber | – | replace | All goods receipts on the purchase orders referenced by any invoice. |
| `vendors` | ID | – | replace | All vendors, approved and unapproved. |
| `invoice_payments` | requestId | paymentStatusDate | merge | Payments made through Concur Invoice Pay that Concur has already extracted. |
| `localized_data` | Type, Code, LangCode | – | replace | Readable names for Concur's codes, such as approval statuses, payment statuses, and pay methods. |

Use these exact names as the `--source-table` parameter in the `ingestr ingest` command.

### Invoices

`--interval-start` and `--interval-end` select invoices by the date they last changed. `invoices` fetches each invoice's details separately, so it takes longer than `invoice_digests`. Without an interval, it reads every invoice in the account.

`purchase_orders` and `purchase_order_receipts` ignore the interval and reload in full on every run, because a purchase order can change, for example when it's closed, without any of its invoices changing. Each run reads every invoice and fetches the details of each one, so these tables are slow on large accounts; schedule them less often than the invoice tables if needed.

Concur has no way to list all purchase orders, so `purchase_orders` and `purchase_order_receipts` only cover purchase orders that an invoice refers to. Purchase requests can't be listed through Concur's API, so ingestr doesn't support them.
