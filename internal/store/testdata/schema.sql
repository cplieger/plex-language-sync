CREATE TABLE applied(
	server integer not null references servers(id) on delete cascade,
	user text not null,
	episode text not null,
	written_at integer not null,
	source integer not null,
	version integer not null,
	from_user text not null,
	part integer not null,
	audio integer not null,
	subtitle integer not null,
	subtitle_unknown integer not null check(subtitle_unknown in (0, 1)),
	primary key(server, user, episode)
) strict, without rowid;
CREATE TABLE changes(
	id integer primary key autoincrement,
	server integer not null references servers(id) on delete cascade,
	changed_at integer not null,
	user text not null,
	name text not null,
	show text not null,
	season integer not null,
	episode integer not null,
	audio_from text not null,
	audio_to text not null,
	subtitle_from text not null,
	subtitle_to text not null,
	source integer not null,
	from_name text not null
) strict;
CREATE TABLE choices(
	server integer not null references servers(id) on delete cascade,
	show text not null,
	user text not null,
	season integer not null,
	picked_at integer not null,
	choice text not null,
	primary key(server, show, user, season)
) strict, without rowid;
CREATE TABLE profiles(
	server integer not null references servers(id) on delete cascade,
	user text not null,
	audio text not null,
	subtitle text not null,
	primary key(server, user, audio)
) strict, without rowid;
CREATE TABLE servers(
	id integer primary key autoincrement,
	machine text not null unique
) strict;
CREATE INDEX changes_by_server on changes(server);
CREATE INDEX changes_by_time on changes(changed_at, id);
