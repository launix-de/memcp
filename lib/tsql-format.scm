/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* FORMAT owns .NET pattern and culture semantics in the SQL frontend.
The native date/string primitives receive plain values, never SQL types.
https://learn.microsoft.com/en-us/sql/t-sql/functions/format-transact-sql
https://learn.microsoft.com/en-us/dotnet/standard/base-types/standard-numeric-format-strings
https://learn.microsoft.com/en-us/dotnet/standard/base-types/standard-date-and-time-format-strings
https://learn.microsoft.com/en-us/dotnet/standard/base-types/custom-numeric-format-strings
https://learn.microsoft.com/en-us/dotnet/standard/base-types/custom-date-and-time-format-strings */
(define tsql_format_culture (close_procedure ((lambda (raise_error)
	(lambda (culture)
		(if (or (nil? culture) (equal? culture ""))
			(raise_error 9818 "FORMAT culture must not be NULL or empty" 1)
			(begin
				(define culture (toLower culture))
				(if (has? '("en" "en-us" "en-gb") culture) "us_english"
					(has? '("de" "de-de") culture) "Deutsch"
					(error "unsupported FORMAT culture: " culture)))))) tsql_raise_error)))

/* Decimal rounding operates on declared numeric text. Integral BIGINT values
and DECIMAL(p,0) never pass through floating-point conversion or ABS(MIN_INT).
A carry touches only the final non-nine digit and its nine suffix, using
linear scalar string operations even for long fractional masks. */
(define tsql_format_number (close_procedure ((lambda (culture_profile)
	(lambda (value pattern culture) (begin
		(define language (culture_profile culture))
		(define german (equal? language "Deutsch"))
		(if (nil? value) nil
			(or (nil? pattern) (equal? pattern "")) (if german (replace value "." ",") value)
			/* Two or more letters without a placeholder form a literal
			custom pattern. A lone letter denotes a standard format. */
			(regexp_test pattern "^[A-Za-z]{2,}$") (concat (if (equal? (substr value 0 1) "-") "-" "") pattern)
			(begin
				(define grouped (regexp_test pattern "^[Nn][0-9]{0,2}$"))
				(if (or grouped (regexp_test pattern "^0+(?:\\.0+)?$")) true
					(error "unsupported FORMAT numeric pattern: " pattern))
				(define mask (split pattern "."))
				(define scale (if grouped (if (equal? (strlen pattern) 1) 2 (simplify (substr pattern 1)))
					(> (count mask) 1) (strlen (cadr mask)) 0))
				(define negative (equal? (substr value 0 1) "-"))
				(define parts (split (if negative (substr value 1) value) "."))
				(define whole (car parts))
				(define fraction (if (> (count parts) 1) (cadr parts) ""))
				(define digits (concat whole (substr (concat fraction (string_repeat "0" scale)) 0 scale)))
				(define carry (and (> (strlen fraction) scale)
					(has? '("5" "6" "7" "8" "9") (substr fraction scale 1))))
				(define digits (if (not carry) digits (begin
					(define prefix (regexp_replace digits "9+$" ""))
					(define last (- (strlen prefix) 1))
					(if (< last 0) (concat "1" (string_repeat "0" (strlen digits)))
						(concat (substr prefix 0 last) (+ (simplify (substr prefix last)) 1)
							(string_repeat "0" (- (strlen digits) (strlen prefix))))))))
				(define point (- (strlen digits) scale))
				(define whole (substr digits 0 point))
				/* Group the rounded integer part so a carry can introduce
				a new leading group. Preserve all digits of BIGINT/DECIMAL. */
				(define first (+ 1 (mod (- point 1) 3)))
				(define integral (if grouped
					(reduce_range (intdiv (- point first) 3) (lambda (acc index)
						(concat acc (if german "." ",") (substr whole (+ first (* index 3)) 3)))
						(substr whole 0 first))
					(concat (string_repeat "0" (max 0 (- (strlen (car mask)) point))) whole)))
				(concat (if (and negative (not (regexp_test digits "^0+$"))) "-" "")
					integral
					(if (equal? scale 0) "" (concat (if german "," ".")
						(substr digits point))))))))) tsql_format_culture)))

(define tsql_format_integral_text (close_procedure (lambda (value)
	(if (nil? value) nil (string value)))))
/* SQL Server maps FLOAT/REAL to Framework Double/Single. Preserve their
significant decimal digits before applying the custom mask's final rounding;
scientific notation is expanded as scalar text, never via an integer cast.
https://learn.microsoft.com/dotnet/api/system.double.tostring?view=netframework-4.8.1 */
(define tsql_format_float_text (close_procedure (lambda (value precision)
	(if (nil? value) nil (equal? value 0) "0" (begin
		(define negative (< value 0))
		(define parts (split (format_general (if negative (- 0 value) value) precision) "e"))
		(if (equal? (count parts) 1) (concat (if negative "-" "") (car parts)) (begin
			(define coefficient (split (car parts) "."))
			(define digits (replace (car parts) "." ""))
			(define point (+ (strlen (car coefficient)) (simplify (cadr parts))))
			(concat (if negative "-" "")
				(if (<= point 0) (concat "0." (string_repeat "0" (- 0 point)) digits)
					(>= point (strlen digits)) (concat digits (string_repeat "0" (- point (strlen digits))))
					(concat (substr digits 0 point) "." (substr digits point)))))))))))

/* .NET's German month abbreviations differ from SQL DATENAME (Mrz/Mär).
These bounded locale tokens are frontend data, independent of date carriers. */
(define tsql_format_short_months '("Jan" "Feb" "Mrz" "Apr" "Mai" "Jun" "Jul" "Aug" "Sep" "Okt" "Nov" "Dez"))
(define tsql_format_short_weekdays '("Mo" "Di" "Mi" "Do" "Fr" "Sa" "So"))
(define tsql_format_french_months '("janvier" "février" "mars" "avril" "mai" "juin" "juillet" "août" "septembre" "octobre" "novembre" "décembre"))
(define tsql_format_french_short_months '("janv." "févr." "mars" "avr." "mai" "juin" "juil." "août" "sept." "oct." "nov." "déc."))
(define tsql_format_french_weekdays '("lundi" "mardi" "mercredi" "jeudi" "vendredi" "samedi" "dimanche"))
(define tsql_format_french_short_weekdays '("lun." "mar." "mer." "jeu." "ven." "sam." "dim."))
(define tsql_format_calendar_token (close_procedure ((lambda (months weekday short_months short_weekdays english_months
	french_months french_short_months french_weekdays french_short_weekdays)
	(lambda (value token language) (begin
		(define width (strlen token))
		(define head (substr token 0 1))
		(if (equal? head "\\") (if (equal? width 2) (substr token 1) nil)
			(or (equal? head "'") (equal? head "\""))
			(if (and (>= width 2) (equal? (substr token (- width 1)) head))
				(regexp_replace (substr token 1 (- width 2)) "\\\\(.)" "$1") nil)
			(equal? head "%") nil
			(and (equal? language "fr-FR") (>= width 3) (equal? head "d"))
			(nth (if (equal? width 3) french_short_weekdays french_weekdays) (extract_date value "WEEKDAY"))
			(and (equal? language "fr-FR") (>= width 3) (equal? head "M"))
			(nth (if (equal? width 3) french_short_months french_months) (- (extract_date value "MONTH") 1))
			(equal? head "d") (if (>= width 4) (weekday value language)
				(equal? width 3) (if (equal? language "Deutsch")
					(nth short_weekdays (extract_date value "WEEKDAY")) (substr (weekday value language) 0 3))
				(equal? width 2) (format_date value "%d") (string (extract_date value "DAY")))
			(equal? head "M") (if (>= width 4) (months value language)
				(equal? width 3) (if (equal? language "Deutsch")
					(nth short_months (- (extract_date value "MONTH") 1)) (nth english_months (- (extract_date value "MONTH") 1)))
				(equal? width 2) (format_date value "%m") (string (extract_date value "MONTH")))
			(equal? head "y") (begin
				(define year (extract_date value "YEAR"))
				(define text (string (if (<= width 2) (mod year 100) year)))
				(concat (string_repeat "0" (max 0 (- width (strlen text)))) text))
			(has? '("H" "h" "m" "s") head) (begin
				(define part (extract_date value (match head "m" "MINUTE" "s" "SECOND" _ "HOUR")))
				(define number (if (equal? head "h") (+ 1 (mod (+ part 11) 12)) part))
				(concat (if (and (> width 1) (< number 10)) "0" "") number))
			(equal? head "t") (begin
				(define marker (if (< (extract_date value "HOUR") 12) "AM" "PM"))
				(if (equal? width 1) (substr marker 0 1) marker))
			(equal? token "/") (if (equal? language "Deutsch") "." "/")
			(regexp_test token "^[fFzKg]$") (error "unsupported FORMAT clock or era pattern: " token)
			token)))) tsql_datename_month tsql_datename_weekday tsql_format_short_months tsql_format_short_weekdays tsql_calendar_month_names
	tsql_format_french_months tsql_format_french_short_months tsql_format_french_weekdays tsql_format_french_short_weekdays)))

(define tsql_format_calendar (close_procedure ((lambda (culture_profile fragment)
	(lambda (value pattern culture) (begin
		(define language (if (and (not (nil? culture)) (has? '("fr" "fr-fr") (toLower culture)))
			"fr-FR" (culture_profile culture)))
		(if (nil? value) nil (begin
			/* Standard patterns expand before individual custom tokens.
			The day/month order varies even within the same language. */
			(define pattern (if (or (nil? pattern) (equal? pattern "")) "G" pattern))
			(define pattern (if (has? '("d" "G") pattern) (begin
				(define german (equal? language "Deutsch"))
				(define day_first (or (equal? (toLower culture) "en-gb") (equal? language "fr-FR")))
				(concat (if german "dd.MM.yyyy" day_first "dd/MM/yyyy" "M/d/yyyy")
					(if (equal? pattern "d") "" (or german day_first) " HH:mm:ss" " h:mm:ss tt")))
				pattern))
			(if (<= (strlen pattern) 1) (error "unsupported FORMAT standard calendar pattern: " pattern) true)
			/* Escapes and quotes take precedence over token runs. Percent selects
			a single custom token even where a lone letter means a standard format. */
			(define tokens (regexp_matches pattern "(?s)\\\\.|'(?:[^'\\\\]|\\\\.)*'|\"(?:[^\"\\\\]|\\\\.)*\"|%[dMyhHmst]|d+|M+|y+|H+|h+|m+|s+|t+|."))
			(reduce tokens (lambda (text token)
				(if (nil? text) nil (begin
					(define token (if (and (equal? (strlen token) 2) (equal? (substr token 0 1) "%"))
						(substr token 1) token))
					(define part (fragment value token language))
					(if (nil? part) nil (concat text part))))) "")))))) tsql_format_culture tsql_format_calendar_token)))

(define tsql_compile_format (lambda (infos) (begin
	(if (or (equal? (count infos) 2) (equal? (count infos) 3)) true
		(error "FORMAT requires value, pattern and optional culture"))
	(define input (car infos))
	(define type (sql_info_type input))
	(define numeric (has? '("TINYINT" "SMALLINT" "INT" "INTEGER" "BIGINT" "DECIMAL" "NUMERIC" "REAL" "FLOAT" "MONEY" "SMALLMONEY") type))
	(define calendar (has? '("DATE" "DATETIME" "DATETIME2" "SMALLDATETIME") type))
	(if (or numeric calendar (has? '("TIME" "DATETIMEOFFSET") type)) true
		(tsql_raise_error 8116 (concat "Argument data type " type " is invalid for FORMAT") 1))
	(if (or numeric calendar) true (error "unsupported FORMAT temporal declaration: " type))
	(define pattern (sql_info_formula (tsql_convert_value_info (cadr infos) "NVARCHAR" '(4000))))
	(define culture (if (equal? (count infos) 3)
		(sql_info_formula (tsql_convert_value_info (nth infos 2) "NVARCHAR" '(4000)))
		(list 'if (list 'equal? (tsql_language_formula) "Deutsch") "de-DE" "en-US")))
	(define formula (if calendar (tsql_calendar_difference_formula input)
		(has? '("DECIMAL" "NUMERIC" "MONEY" "SMALLMONEY") type)
		(list tsql_decimal_text (sql_info_formula input)
			(if (has? '("MONEY" "SMALLMONEY") type) 4
				(cadr (tsql_decl_dimensions type (sql_info_dimensions input)))))
		(has? '("FLOAT" "REAL") type)
		(list tsql_format_float_text (sql_info_formula input) (if (equal? type "REAL") 7 15))
		(list tsql_format_integral_text (sql_info_formula input))))
	(sql_info (list (if calendar tsql_format_calendar tsql_format_number) formula pattern culture)
		(list "NVARCHAR" '(4000)) '("utf8mb4_general_ci" 4)))))
