CREATE TABLE Albums (
    SingerId INT64 NOT NULL,
    AlbumId INT64 NOT NULL,
    Title STRING(80)
) PRIMARY KEY (SingerId, AlbumId);
