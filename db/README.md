# db

One shared GORM handle for MySQL and MariaDB, opened on first use. Configuration is read from viper under
`database.*`: see `db_config.yml`.

```go
g := db.MustGet()               // opens the connection; panics if that fails
g.AutoMigrate(&User{})
g.WithContext(ctx).Create(&user)

if db.Get() == nil {            // or without a panic
	log.Fatal(db.GetError())
}
defer db.Close()
```

## Values stay out of the log

- Statements are logged with `?` in place of their values, also with `database.debug: true`.
- A duplicate key is `gorm.ErrDuplicatedKey` and a broken foreign key is `gorm.ErrForeignKeyViolated`: the text of the
  database names the value (`Duplicate entry 'ann@example.com' for key ...`). Check with
  `errors.Is(err, gorm.ErrDuplicatedKey)`; `errors.As` to a `*mysql.MySQLError` no longer finds these errors.
- Other errors are logged without what is quoted in them: `Incorrect integer value: '?' for column ...`. The error that
  the caller gets is complete, so a service that logs it itself logs the value.
- SQL that the service builds with values in it is logged as it is: pass values as parameters.

`gorm.ErrRecordNotFound` is not logged: a lookup that finds nothing is an answer. With `database.debug: true` its
statement is printed like any other.

## Connection pool

The defaults are for low-traffic services, where the risk is not too many connections but one that sat idle until the
server or a proxy dropped it, and then stalls or fails with `invalid connection`.

| Key | `database/sql` | Default here | Why |
|---|---|---|---|
| `max_open_conns` | 0 (no limit) | 0 (no limit) | with several instances, keep instances × limit below the server's `max_connections` |
| `max_idle_conns` | 2 | 5 | a small warm pool |
| `conn_max_lifetime_seconds` | 0 (forever) | 3600 | replaces a connection by age |
| `conn_max_idle_time_seconds` | 0 (forever) | 300 | closes idle connections before the server does; lower it if `wait_timeout` is below 300 |
