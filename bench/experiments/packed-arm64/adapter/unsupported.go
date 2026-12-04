package main

type unsupportedRequest string

func (e unsupportedRequest) Error() string { return string(e) }
