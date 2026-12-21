Description: Reconnect to the database after its credentials are rotated.
Authors: [Sathish](https://github.com/sathish-thangaraj)
Component: General
Issues: 7575

You can rotate the database username and password without restarting the workflow controller or the Argo Server.
Update the secret when you change the credentials in the database.
When PostgreSQL or MySQL rejects a login, Argo reads the secret again, reconnects and retries the operation.
If the secret still has the old credentials at that point, operations that need a new database connection fail until you update it.
After a failed attempt, Argo waits 10 seconds before a rejected login makes it read the secret again.
This applies to the workflow archive, node status offloading, synchronization and memoization.
